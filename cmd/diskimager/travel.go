package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows/registry"
	"offline.management/diskimager/internal/agent"
	"offline.management/diskimager/internal/uploadapi"
	"offline.management/diskimager/internal/winsys"
)

// Travel mode: for a laptop that crosses a border carrying nothing. A
// technician switches it on for the PC on the portal (portal/travel.go);
// the tray menu's "Travel mode" then runs the procedure here, in the
// service.
//
// Leaving: back up; put the restore system on this PC's own disk (its
// Windows recovery image with its drivers and the Wi-Fi network it is on,
// as for an ARM PC's restore stick, usbpe.go); tell the portal, which
// approves the wipe against that checked backup; restart into the restore
// system, once. It runs from memory, wipes the disk and writes the gold
// image.
//
// Coming back: the same restart, from the gold image. Nothing is approved
// here: the restore system shows a code, and a technician approves it.
//
// No stick is needed, and BitLocker stays out of the way: the start-up
// files are Microsoft's own, already on this PC, and BitLocker is suspended
// for that one restart so they can read the image from the drive.

// travelJobState is the procedure's progress, for the tray.
type travelJobState struct {
	Running bool   `json:"running,omitempty"`
	Step    string `json:"step,omitempty"`  // what it is doing, in words
	Error   string `json:"error,omitempty"` // why it stopped
	Restart bool   `json:"restart,omitempty"`
}

var travelJob struct {
	mu sync.Mutex
	s  travelJobState
}

func travelState() *travelJobState {
	travelJob.mu.Lock()
	defer travelJob.mu.Unlock()
	if travelJob.s == (travelJobState{}) {
		return nil
	}
	s := travelJob.s
	return &s
}

func travelDir() string { return filepath.Join(dataDir(), "travel-boot") }

// startTravel starts the procedure for the state the portal last told.
func startTravel(a *agent.Agent, user string, logf func(string, ...any)) error {
	st := a.Status()
	if st.Travel == nil {
		return errors.New("travel mode is not switched on for this PC. A technician switches it on on the PC's page of the website.")
	}
	if st.Status.State == uploadapi.DeviceImaging {
		return errors.New("a backup is running: wait for it to finish")
	}
	travelJob.mu.Lock()
	if travelJob.s.Running {
		travelJob.mu.Unlock()
		return errors.New("the travel procedure is already running")
	}
	travelJob.s = travelJobState{Running: true, Step: "Starting"}
	travelJob.mu.Unlock()
	leaving := st.Travel.State != uploadapi.TravelAway
	logf("travel: started by %s (%s)", nonEmptyStr(user, "the PC's user"), map[bool]string{true: "leaving, with " + st.Travel.Image, false: "coming back"}[leaving])
	go func() {
		step := func(what string) {
			logf("travel: %s", what)
			a.TravelStep(what)
			travelJob.mu.Lock()
			travelJob.s.Step = what
			travelJob.mu.Unlock()
		}
		release := a.Hold() // no update of DiskImager between the steps
		err := runTravel(context.Background(), a, user, leaving, step, logf)
		release()
		travelJob.mu.Lock()
		travelJob.s.Running = false
		if err != nil {
			travelJob.s.Error = err.Error()
			logf("travel: stopped: %v", err)
		} else {
			travelJob.s.Restart = true
		}
		travelJob.mu.Unlock()
		if err != nil {
			// The PC's page says why it stopped, for a few minutes.
			a.TravelStep(uploadapi.TravelStopped + err.Error())
			time.AfterFunc(5*time.Minute, func() {
				travelJob.mu.Lock()
				idle := !travelJob.s.Running
				travelJob.mu.Unlock()
				if idle {
					a.TravelStep("")
				}
			})
			cleanTravelBoot(logf)
		}
	}()
	return nil
}

// backupAndWait backs this PC up now and returns the backup's ID once the
// website has it, checked.
func backupAndWait(a *agent.Agent) (string, error) {
	before := a.Status().Status.Last
	if err := a.StartBackup(uploadapi.OriginLocal); err != nil {
		return "", fmt.Errorf("the backup could not start: %w", err)
	}
	for {
		time.Sleep(2 * time.Second)
		s := a.Status().Status
		if s.State == uploadapi.DeviceImaging || s.Last == nil || s.Last == before || (before != nil && s.Last.Finished.Equal(before.Finished)) {
			continue
		}
		if !s.Last.OK {
			return "", fmt.Errorf("the backup failed (%s): nothing was changed on this PC", s.Last.Message)
		}
		if s.Last.UploadID == "" {
			return "", errors.New("the backup did not go to the website: nothing was changed on this PC")
		}
		return s.Last.UploadID, nil
	}
}

func runTravel(ctx context.Context, a *agent.Agent, user string, leaving bool, step func(string), logf func(string, ...any)) error {
	backup := ""
	if leaving {
		step("Backing up this PC")
		var err error
		if backup, err = backupAndWait(a); err != nil {
			return err
		}
	}
	step("Preparing the restore system on this PC (a few minutes)")
	if err := makeTravelBoot(ctx, logf); err != nil {
		return err
	}
	if leaving {
		step("Asking the website to approve")
		c := a.Client()
		if c == nil {
			return errors.New("this PC is not registered with the website")
		}
		lctx, cancel := context.WithTimeout(ctx, time.Minute)
		_, err := c.TravelLeave(lctx, backup, travelSetup(lctx, user))
		cancel()
		if err != nil {
			return fmt.Errorf("the website did not approve: %w", err)
		}
	}
	step("Restarting into the restore system")
	out, err := winsys.PowerShellLines(ctx, travelArmScript, []string{"OM_DST=" + travelDir()}, func(line string) {
		if strings.HasPrefix(line, "NOTE ") {
			logf("travel: %s", strings.TrimSpace(line))
		}
	})
	if err != nil {
		return fmt.Errorf("the next start could not be set: %s", lastScriptLine(out))
	}
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return winsys.HiddenCmd(sctx, winsys.System32("shutdown.exe"), "/r", "/t", "20", "/d", "p:4:1",
		"/c", "offline.management travel mode: this PC restarts into its restore system").Run()
}

// travelBootScript puts the image peHead made into $env:OM_DST and makes
// its start-up entry, not yet chosen for the next start.
const travelBootScript = peHead + `  $dst = $env:OM_DST
  $drive = $dst.Substring(0, 2)
  $rel = $dst.Substring(2)
  Step 4 'Putting it on this PC''s disk'
  New-Item -ItemType Directory $dst -Force | Out-Null
  Move-Item "$w\boot.wim" "$dst\boot.wim" -Force
  Move-Item "$w\boot.sdi" "$dst\boot.sdi" -Force
  Step 5 'Making its start-up entry'
  $dev = [regex]::Match((bcdedit /create /d 'offline.management restore' /device), '\{[0-9a-f-]+\}').Value
  if (-not $dev) { throw 'The start-up settings could not be made.' }
  Set-Content "$dst\bcd.txt" -Encoding ascii $dev
  bcdedit /set $dev ramdisksdidevice "partition=$drive" | Out-Null
  bcdedit /set $dev ramdisksdipath "$rel\boot.sdi" | Out-Null
  $g = [regex]::Match((bcdedit /create /d 'offline.management restore' /application osloader), '\{[0-9a-f-]+\}').Value
  if (-not $g) { throw 'The start-up entry could not be made.' }
  Add-Content "$dst\bcd.txt" -Encoding ascii $g
  $ram = "ramdisk=[$drive]$rel\boot.wim,$dev"
  $load = if ((bcdedit /enum '{current}') -match 'winload\.efi') { '\windows\system32\boot\winload.efi' } else { '\windows\system32\boot\winload.exe' }
  foreach ($a in @('device', $ram), @('osdevice', $ram), @('path', $load), @('systemroot', '\windows'), @('winpe', 'yes'), @('detecthal', 'yes')) {
    bcdedit /set $g $a[0] $a[1] | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "The start-up entry could not be written ($($a[0]))." }
  }
  "DONE $count drivers, image $([int]((Get-Item "$dst\boot.wim").Length / 1MB)) MB, entry $g"
` + peFoot

// travelSetup reads this Windows' language and time zone, for setup on
// the travel image not to ask, and names the account after user (as
// DOMAIN\name), who started the trip. nil if they cannot be read.
// shortcut: the system's locale stands for the user's formats and
// keyboard (the service does not run as the user); read the signed-in
// user's own when a laptop's keyboard differs from its system locale.
func travelSetup(ctx context.Context, user string) *uploadapi.LocalSetup {
	out, err := winsys.PowerShell(ctx, `Write-Output ((Get-WinSystemLocale).Name + '|' + (Get-UICulture).Name + '|' + (Get-TimeZone).Id)`, nil)
	f := strings.Split(strings.TrimSpace(out), "|")
	if err != nil || len(f) != 3 {
		return nil
	}
	if strings.HasPrefix(user, "S-1-") {
		// Windows could not name the account (seen with a work account):
		// its profile folder carries the name.
		name := ""
		if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList\`+user, registry.QUERY_VALUE); err == nil {
			if p, _, err := k.GetStringValue("ProfileImagePath"); err == nil {
				name = filepath.Base(p)
			}
			k.Close()
		}
		user = name
	}
	return &uploadapi.LocalSetup{User: user[strings.LastIndex(user, `\`)+1:], Locale: f[0], UILanguage: f[1], TimeZone: f[2]}
}

// travelArmScript chooses the entry for the next start, once, and lets
// the start-up files read the image from an encrypted drive that once.
const travelArmScript = `$ErrorActionPreference = 'Stop'
try {
  $dst = $env:OM_DST
  $ids = @(Get-Content "$dst\bcd.txt")
  if ($ids.Count -lt 2) { throw 'The restore system''s start-up entry is missing.' }
  $drive = $dst.Substring(0, 2)
  $bl = Get-BitLockerVolume -MountPoint $drive -ErrorAction SilentlyContinue
  if ($bl -and $bl.ProtectionStatus -eq 'On') {
    Suspend-BitLocker -MountPoint $drive -RebootCount 1 | Out-Null
    "NOTE BitLocker on $drive suspended for one restart"
  }
  bcdedit /bootsequence $ids[1] | Out-Null
  if ($LASTEXITCODE -ne 0) { throw 'The next start could not be set.' }
  'DONE'
} catch {
  "FAIL $($_.Exception.Message)"
  exit 1
}
`

// travelCleanScript removes the entries and the image: after a procedure
// that stopped, and at the service's start (the image holds a Wi-Fi key).
const travelCleanScript = `$dst = $env:OM_DST
if (Test-Path "$dst\bcd.txt") { foreach ($id in Get-Content "$dst\bcd.txt") { if ($id -match '^\{[0-9a-f-]+\}$') { bcdedit /delete $id /f | Out-Null } } }
Remove-Item $dst -Recurse -Force -ErrorAction SilentlyContinue
`

func makeTravelBoot(ctx context.Context, logf func(string, ...any)) error {
	cleanTravelBoot(logf)
	exe, err := fetchRestoreProgram(ctx, "omrestore-"+runtime.GOARCH+".exe")
	if err != nil {
		return fmt.Errorf("the restore program could not be downloaded: %w", err)
	}
	defer os.Remove(exe)
	out, err := winsys.PowerShellLines(ctx, travelBootScript, []string{
		"OM_WORK=" + filepath.Join(restoreUSBDir(), "pe-travel"),
		"OM_EXE=" + exe,
		"OM_DST=" + travelDir(),
		"OM_WIFI=1",
	}, func(line string) {
		if strings.HasPrefix(line, "STEP ") || strings.HasPrefix(line, "NOTE ") || strings.HasPrefix(line, "DONE ") {
			logf("travel: %s", strings.TrimSpace(line))
		}
	})
	if err != nil {
		return fmt.Errorf("the restore system could not be prepared: %s", lastScriptLine(out))
	}
	return nil
}

// cleanTravelBoot removes what an earlier procedure left, if anything.
func cleanTravelBoot(logf func(string, ...any)) {
	if _, err := os.Stat(travelDir()); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := winsys.PowerShellLines(ctx, travelCleanScript, []string{"OM_DST=" + travelDir()}, func(string) {}); err != nil {
		logf("travel: removing the restore system from the disk: %v", err)
	}
}

// travelConfirm is what the tray asks before the procedure starts.
func travelConfirm(t *uploadapi.Travel) string {
	if t.State == uploadapi.TravelAway {
		return "Bring this laptop's own Windows back?\n\n" +
			"The laptop restarts and shows a restore code. Read that code to your technician: they approve it, and the laptop's backup is put back. That takes a while and needs the internet; keep it plugged in.\n\n" +
			"Everything on the laptop now (" + t.Image + ") is replaced. Save what you made on this trip somewhere else first: when you choose Yes, all open programs are closed.\n\nRestart now?"
	}
	return "Prepare this laptop for travel?\n\n" +
		"1. It is backed up now.\n" +
		"2. It restarts, its disk is wiped, and " + t.Image + " is put on it. That takes a while and needs the internet; keep it plugged in.\n\n" +
		"After that, NOTHING of yours is on this laptop. To get it back after your trip, choose Travel mode again and call your technician: only they can approve it.\n\n" +
		"SAVE YOUR WORK FIRST: when you choose Yes, all open programs are closed. Start now?"
}
