package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"offline.management/diskimager/internal/cloud"
	"offline.management/diskimager/internal/usbstick"
	"offline.management/diskimager/internal/winsys"
)

// The restore stick of an ARM PC. The portal's restore system (Linux) has
// no drivers for ARM PCs: each model needs its own, and they arrive in
// Linux long after the PC is sold. Windows has them, on this PC: so the
// stick is this PC's own Windows recovery image (winre.wim, which every
// Windows PC has), with this PC's drivers added, starting the portal's
// restore program for Windows. Nothing of Microsoft's is downloaded or
// published: the stick is made from the PC's own copy, for PCs of its
// model.

// peStickNeeds is the room the stick needs: the recovery image with
// drivers is 1 to 2 GB.
const peStickNeeds = 3 << 30

// peStickScript builds the stick on disk $env:OM_DISK from the work
// folder $env:OM_WORK, with the restore program $env:OM_EXE. It prints
// "STEP <n> <what>" as it goes.
const peStickScript = peHead + peStickTail + peFoot

// peHead makes $w\boot.wim (and boot.sdi): this PC's recovery image with
// its drivers and the restore program. With $env:OM_WIFI, the Wi-Fi
// network the PC is on now goes in too (travel.go).
const peHead = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = [Text.Encoding]::UTF8
$w = $env:OM_WORK
$n = [int]$env:OM_DISK
$mounted = $false
function Step($i, $what) { "STEP $i $what" }
if (Test-Path "$w\mnt") { try { Dismount-WindowsImage -Path "$w\mnt" -Discard | Out-Null } catch {} }
Remove-Item $w -Recurse -Force -ErrorAction SilentlyContinue
New-Item -ItemType Directory "$w\drv", "$w\mnt" -Force | Out-Null
try {
  Step 1 'Copying this PC''s Windows recovery image'
  $info = reagentc /info
  $loc = ''
  foreach ($l in $info) { $i = $l.IndexOf('\\?\GLOBALROOT'); if ($i -ge 0) { $loc = $l.Substring($i).Trim() } }
  if (-not $loc) { throw 'This PC''s Windows recovery image is switched off or missing (reagentc /info shows no location).' }
  dism /English /Export-Image "/SourceImageFile:$loc\winre.wim" /SourceIndex:1 "/DestinationImageFile:$w\boot.wim" | Out-Null
  if (-not (Test-Path "$w\boot.wim")) { throw "This PC's Windows recovery image could not be copied from $loc." }
  try { [IO.File]::Copy("$loc\boot.sdi", "$w\boot.sdi", $true) } catch {}

  Step 2 'Collecting this PC''s drivers'
  # What a restore needs: the disk, USB, network, keyboard and the system
  # devices they hang off. Not the screen, sound or camera drivers (large,
  # and Windows PE shows its screen without them).
  $skip = 'Display', 'Camera', 'MEDIA', 'AudioProcessingObject', 'SoftwareComponent', 'Printer', 'Sensor', 'Bluetooth', 'ComputeAccelerator', 'Biometric', 'Image', 'Monitor'
  $count = 0
  foreach ($d in Get-WindowsDriver -Online) {
    if ($skip -notcontains $d.ClassName) { pnputil /export-driver $d.Driver "$w\drv" | Out-Null; $count++ }
  }

  Step 3 'Adding the drivers and the restore program'
  Mount-WindowsImage -ImagePath "$w\boot.wim" -Index 1 -Path "$w\mnt" | Out-Null
  $mounted = $true
  if ($count -gt 0) { try { Add-WindowsDriver -Path "$w\mnt" -Driver "$w\drv" -Recurse | Out-Null } catch { "NOTE drivers: $_" } }
  if (-not (Test-Path "$w\boot.sdi")) { Copy-Item "$w\mnt\Windows\Boot\DVD\EFI\boot.sdi" "$w\boot.sdi" }
  # In System32, by a path without spaces or variables of its own:
  # winpeshl.ini expands %SYSTEMROOT% and little else, and a program it
  # cannot start ends Windows PE (the PC restarts).
  $sys = "$w\mnt\Windows\System32"
  Copy-Item $env:OM_EXE "$sys\omrestore.exe" -Force
  if ($env:OM_WIFI) {
    # The Wi-Fi network this PC is on now, with its key: the restore
    # system has no other way onto it. It stays on this PC's disk, inside
    # the image, and goes when the disk is rewritten.
    # Which one: Windows' own list of connected networks first (netsh's
    # "show interfaces" is refused when location access is off, Windows
    # 11 24H2), then netsh.
    $prof = ''
    try {
      $wl = @(Get-NetAdapter -Physical -ErrorAction Stop | Where-Object { $_.Status -eq 'Up' -and $_.NdisPhysicalMedium -eq 9 })
      foreach ($a in $wl) { $n = (Get-NetConnectionProfile -InterfaceIndex $a.ifIndex -ErrorAction SilentlyContinue).Name; if ($n) { $prof = [string]$n } }
    } catch {}
    if (-not $prof) {
      foreach ($l in (netsh wlan show interfaces)) { if ($l -match '^\s*Profile\s*:\s*(.+?)\s*$') { $prof = $Matches[1] } }
    }
    if ($prof) {
      New-Item -ItemType Directory "$sys\omwifi" -Force | Out-Null
      $out = (netsh wlan export profile "name=$prof" key=clear "folder=$sys\omwifi" | Out-String).Trim()
      if (@(Get-ChildItem "$sys\omwifi" -Filter *.xml -ErrorAction SilentlyContinue).Count -gt 0) { "NOTE Wi-Fi network $prof added" }
      else { "NOTE Wi-Fi network $prof NOT added; the restore system will ask for it: $out" }
    } else {
      "NOTE no Wi-Fi network in use (or Windows did not say which): the restore system uses a cable, or asks for a network"
    }
  }
  # What the screen shows is also kept on the stick (omrestore.log), for
  # whoever helps when a restore goes wrong.
  Set-Content "$sys\omrestore.cmd" -Encoding ascii @('@echo off', 'title offline.management restore',
    'echo.', 'echo   offline.management restore is starting. This takes up to a minute.',
    'wpeinit',
    'if exist %SYSTEMROOT%\System32\omwifi\*.xml net start wlansvc >nul 2>&1',
    'for %%f in (%SYSTEMROOT%\System32\omwifi\*.xml) do netsh wlan add profile filename="%%f" >nul 2>&1',
    'for %%d in (C D E F G H I J K L M N) do if exist %%d:\omrestore.id set OM_LOG=%%d:\omrestore.log',
    # OM_NOTE always names something: ">> %OM_LOG%" with no stick to log
    # to is a syntax error, which ends the script and restarts the PC.
    'set OM_NOTE=nul', 'if defined OM_LOG set OM_NOTE=%OM_LOG%',
    'echo started %DATE% %TIME% >> %OM_NOTE%',
    '%SYSTEMROOT%\System32\omrestore.exe',
    'set OM_END=%ERRORLEVEL%',
    'echo the restore program ended with %OM_END% >> %OM_NOTE%',
    # Never restart without a word: when this script ends, Windows PE
    # restarts the PC.
    'echo.', 'echo   The restore program stopped (%OM_END%). Press a key to restart the PC.', 'pause >nul')
  Set-Content "$sys\winpeshl.ini" -Encoding ascii @('[LaunchApps]', '%SYSTEMROOT%\System32\cmd.exe, /c %SYSTEMROOT%\System32\omrestore.cmd')
  Dismount-WindowsImage -Path "$w\mnt" -Save | Out-Null
  $mounted = $false
`

const peStickTail = `  if ((Get-Item "$w\boot.wim").Length -ge 4GB) { throw 'The recovery image with this PC''s drivers is larger than 4 GB, which the stick''s file system cannot hold.' }

  Step 4 'Preparing the stick'
  $disk = Get-Disk -Number $n
  if ($disk.BusType -ne 'USB') { throw "Disk $n is not a USB disk." }
  $mb = [Math]::Min([int64]30000, [int64](($disk.Size - 64MB) / 1MB))
  Set-Content "$w\dp.txt" -Encoding ascii @("select disk $n", 'clean', 'convert mbr', "create partition primary size=$mb", 'format quick fs=fat32 label=OMRESTORE', 'active', 'assign')
  $out = diskpart /s "$w\dp.txt"
  if ($LASTEXITCODE -ne 0) { throw "diskpart could not prepare the stick: $($out | Select-Object -Last 3)" }
  $u = ''
  for ($i = 0; $i -lt 20 -and -not $u; $i++) {
    $u = [string](Get-Partition -DiskNumber $n -ErrorAction SilentlyContinue | Get-Volume | Where-Object FileSystemLabel -eq 'OMRESTORE').DriveLetter
    if (-not $u) { Start-Sleep 1 }
  }
  if (-not $u) { throw 'The prepared stick got no drive letter.' }
  $u = "${u}:"

  Step 5 'Copying the restore system to the stick'
  New-Item -ItemType Directory "$u\sources", "$u\boot", "$u\EFI\Boot", "$u\EFI\Microsoft\Boot" -Force | Out-Null
  Copy-Item "$w\boot.wim" "$u\sources\boot.wim"
  Copy-Item "$w\boot.sdi" "$u\boot\boot.sdi"
  Set-Content "$u\omrestore.id" -Encoding ascii 'offline.management restore stick'
  # The start-up file this PC itself starts Windows with: the one its
  # Secure Boot list trusts (new PCs trust only Microsoft's 2023
  # certificate; older ones may not hold it).
  $esp = (Get-Partition | Where-Object GptType -eq '{c12a7328-f81f-11d2-ba4b-00a0c93ec93b}' | Select-Object -First 1)
  $vol = ($esp | Get-Volume).Path
  $name = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'bootaa64.efi' } else { 'bootx64.efi' }
  Copy-Item -LiteralPath "${vol}EFI\Microsoft\Boot\bootmgfw.efi" "$u\EFI\Boot\$name"

  Step 6 'Finishing'
  $s = "$u\EFI\Microsoft\Boot\BCD"
  bcdedit /createstore $s | Out-Null
  bcdedit /store $s /create '{ramdiskoptions}' /d Ramdisk | Out-Null
  bcdedit /store $s /set '{ramdiskoptions}' ramdisksdidevice boot | Out-Null
  bcdedit /store $s /set '{ramdiskoptions}' ramdisksdipath \boot\boot.sdi | Out-Null
  $g = [regex]::Match((bcdedit /store $s /create /d 'offline.management restore' /application osloader), '\{[0-9a-f-]+\}').Value
  if (-not $g) { throw 'The stick''s start-up settings could not be made.' }
  $ram = 'ramdisk=[boot]\sources\boot.wim,{ramdiskoptions}'
  foreach ($a in @('device', $ram), @('osdevice', $ram), @('path', '\windows\system32\boot\winload.efi'), @('systemroot', '\windows'), @('winpe', 'yes'), @('detecthal', 'yes')) {
    bcdedit /store $s /set $g $a[0] $a[1] | Out-Null
  }
  bcdedit /store $s /create '{bootmgr}' /d 'Boot Manager' | Out-Null
  bcdedit /store $s /set '{bootmgr}' default $g | Out-Null
  bcdedit /store $s /set '{bootmgr}' displayorder $g | Out-Null
  bcdedit /store $s /set '{bootmgr}' timeout 0 | Out-Null
  if ($LASTEXITCODE -ne 0) { throw 'The stick''s start-up settings could not be written.' }
  "DONE $count drivers, image $([int]((Get-Item "$u\sources\boot.wim").Length / 1MB)) MB"
`

const peFoot = `} catch {
  "FAIL $($_.Exception.Message)"
  exit 1
} finally {
  if ($mounted) { try { Dismount-WindowsImage -Path "$w\mnt" -Discard | Out-Null } catch {} }
  Remove-Item $w -Recurse -Force -ErrorAction SilentlyContinue
}
`

// fetchRestoreProgram downloads the portal's restore program for Windows
// PE on this PC's processor, checked against the portal's checksums.
func fetchRestoreProgram(ctx context.Context, name string) (string, error) {
	if cloudURL == "" {
		return "", errors.New("no offline.management address built in")
	}
	c, err := cloud.New(cloudURL, cloudPin)
	if err != nil {
		return "", err
	}
	var sums bytes.Buffer
	if _, _, err := c.Download(ctx, "/download/omrestore-SHA256SUMS", &sums); err != nil {
		return "", fmt.Errorf("the portal's checksums: %w", err)
	}
	sum, err := usbstick.ChecksumFor(sums.Bytes(), name)
	if err != nil {
		return "", err
	}
	dir := restoreUSBDir()
	os.MkdirAll(dir, 0o755)
	path := filepath.Join(dir, name)
	var buf bytes.Buffer
	if _, got, err := c.Download(ctx, "/download/"+name, &buf); err != nil {
		return "", fmt.Errorf("downloading the restore program: %w", err)
	} else if !bytes.Equal(got, sum) {
		return "", cloud.ErrDamaged
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o700); err != nil {
		return "", err
	}
	return path, nil
}

// writePEStick makes the restore stick of an ARM PC on the USB disk with
// this ID.
func writePEStick(ctx context.Context, id, user string, logf func(string, ...any)) error {
	exe, err := fetchRestoreProgram(ctx, "omrestore-"+runtime.GOARCH+".exe")
	if err != nil {
		return err
	}
	defer os.Remove(exe)
	var d *usbstick.Disk
	for _, x := range usbDisks() {
		if x.ID == id {
			d = &x
			break
		}
	}
	if d == nil {
		return errors.New("the USB stick was removed or changed: choose it again")
	}
	if d.Refused != "" {
		return fmt.Errorf("this disk cannot be used: %s", d.Refused)
	}
	if err := usbstick.Check(*d, peStickNeeds); err != nil {
		return fmt.Errorf("this disk cannot be used: %v", err)
	}
	desc := usbstick.Describe(*d)
	const steps = 6
	setUSB(func(s *usbJobState) { s.Disk, s.State, s.Done, s.Total = desc, "writing", 0, steps })
	logf("restore USB: making this PC's restore stick (its recovery image and drivers) on disk %d, %s, for %s", d.Number, desc, nonEmptyStr(user, "the PC's user"))
	// The script's own "clean" comes after minutes of preparation: check
	// again, just before, that this is still the stick chosen.
	if err := diskpartClean(ctx, d.Number, d.ID, logf); err != nil {
		return err
	}
	out, err := winsys.PowerShellLines(ctx, peStickScript, []string{
		"OM_WORK=" + filepath.Join(restoreUSBDir(), "pe"),
		"OM_DISK=" + fmt.Sprint(d.Number),
		"OM_EXE=" + exe,
	}, func(line string) {
		var n int
		if _, e := fmt.Sscanf(line, "STEP %d", &n); e == nil {
			setUSB(func(s *usbJobState) { s.Done = int64(n - 1) })
			logf("restore USB: %s", strings.TrimSpace(line))
		} else if strings.HasPrefix(line, "NOTE ") || strings.HasPrefix(line, "DONE ") {
			logf("restore USB: %s", strings.TrimSpace(line))
		}
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("the restore stick could not be made: %s", lastScriptLine(out))
	}
	setUSB(func(s *usbJobState) { s.Done = steps })
	return nil
}

// lastScriptLine is why a failed script says it failed.
func lastScriptLine(out string) string {
	last := "no reason given"
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "FAIL ") {
			last = strings.TrimPrefix(l, "FAIL ")
		}
	}
	if len(last) > 400 {
		last = last[:400]
	}
	return last
}
