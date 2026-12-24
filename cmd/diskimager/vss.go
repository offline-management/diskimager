//go:build windows

package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"offline.management/diskimager/internal/winsys"
)

// Shadow copies are created through WMI (Win32_ShadowCopy.Create), which is
// available on client editions of Windows. The "ClientAccessible" context is
// persistent, so every shadow we create is recorded in a small state file
// and removed on exit, or on the next start if the process was killed.

type shadowCopy struct {
	ID     string // {GUID}
	Device string // \\?\GLOBALROOT\Device\HarddiskVolumeShadowCopyN
	Volume string
}

var (
	shadowIDRe     = regexp.MustCompile(`^\{[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}\}$`)
	shadowDeviceRe = regexp.MustCompile(`^\\\\\?\\GLOBALROOT\\Device\\HarddiskVolumeShadowCopy\d+$`)
)

var shadowCreateErrors = map[string]string{
	"1":  "access denied",
	"2":  "invalid argument",
	"3":  "volume not found",
	"4":  "volume not supported",
	"5":  "unsupported shadow copy context",
	"6":  "insufficient storage space for the snapshot",
	"7":  "volume is in use",
	"8":  "maximum number of shadow copies reached",
	"9":  "another shadow copy operation is already in progress",
	"10": "shadow copy provider vetoed the operation",
	"11": "shadow copy provider not registered",
	"12": "shadow copy provider failure",
	"13": "unknown error",
}

func runPowerShell(script string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return runPowerShellEnv(ctx, script, nil)
}

func runPowerShellEnv(ctx context.Context, script string, env []string) (string, error) {
	return winsys.PowerShell(ctx, script, env)
}

func replyLine(s string, prefixes ...string) string { return winsys.ReplyLine(s, prefixes...) }

func createShadow(volume string) (*shadowCopy, error) {
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$r = Invoke-CimMethod -ClassName Win32_ShadowCopy -MethodName Create -Arguments @{ Volume = '%s'; Context = 'ClientAccessible' }
if ($r.ReturnValue -ne 0) { Write-Output ('ERR ' + $r.ReturnValue); exit 0 }
$s = Get-CimInstance -ClassName Win32_ShadowCopy -Filter ("ID='" + $r.ShadowID + "'")
Write-Output ('OK ' + $r.ShadowID + ' ' + $s.DeviceObject)`, strings.ReplaceAll(volume, "'", "''"))
	out, err := runPowerShell(script, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	f := strings.Fields(replyLine(out, "OK ", "ERR "))
	if len(f) >= 2 && f[0] == "OK" && shadowIDRe.MatchString(f[1]) {
		recordShadow(f[1]) // record before validating anything else, so it is never leaked
	}
	if len(f) == 2 && f[0] == "ERR" {
		msg := shadowCreateErrors[f[1]]
		if msg == "" {
			msg = "error " + f[1]
		}
		return nil, fmt.Errorf("shadow copy failed: %s", msg)
	}
	if len(f) != 3 || f[0] != "OK" || !shadowIDRe.MatchString(f[1]) {
		return nil, fmt.Errorf("unexpected shadow copy reply: %q", strings.TrimSpace(out))
	}
	s := &shadowCopy{ID: f[1], Device: f[2], Volume: volume}
	if !shadowDeviceRe.MatchString(s.Device) {
		deleteShadow(s.ID)
		return nil, fmt.Errorf("unexpected shadow copy device %q", s.Device)
	}
	return s, nil
}

func deleteShadow(id string) error {
	if !shadowIDRe.MatchString(id) {
		return fmt.Errorf("invalid shadow id %q", id)
	}
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
Get-CimInstance -ClassName Win32_ShadowCopy -Filter "ID='%s'" | Remove-CimInstance
Write-Output 'OK'`, id)
	out, err := runPowerShell(script, 2*time.Minute)
	if err != nil {
		return err
	}
	if replyLine(out, "OK") != "OK" {
		return fmt.Errorf("unexpected reply: %q", strings.TrimSpace(out))
	}
	forgetShadow(id)
	return nil
}

// shadowStatePath is in the data folder, which only SYSTEM and
// Administrators can write (winsys.SecureDir). It used to be in
// ProgramData\DiskImager, which any user can create first: that file is
// no longer read.
func shadowStatePath() string { return filepath.Join(dataDir(), "shadows.txt") }

func readShadowState() []string {
	f, err := os.Open(shadowStatePath())
	if err != nil {
		return nil
	}
	defer f.Close()
	var ids []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if id := strings.TrimSpace(sc.Text()); shadowIDRe.MatchString(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func writeShadowState(ids []string) {
	p := shadowStatePath()
	if len(ids) == 0 {
		os.Remove(p)
		return
	}
	os.WriteFile(p, []byte(strings.Join(ids, "\r\n")+"\r\n"), 0o644)
}

func recordShadow(id string) { writeShadowState(append(readShadowState(), id)) }

func forgetShadow(id string) {
	var keep []string
	for _, x := range readShadowState() {
		if !strings.EqualFold(x, id) {
			keep = append(keep, x)
		}
	}
	writeShadowState(keep)
}

// cleanupOrphanShadows removes shadow copies left behind by a previous run
// that was killed before it could clean up.
func cleanupOrphanShadows(logf func(string, ...any)) {
	for _, id := range readShadowState() {
		if err := deleteShadow(id); err != nil {
			logf("could not remove leftover shadow copy %s: %v", id, err)
			forgetShadow(id) // it most likely no longer exists
		} else {
			logf("removed leftover shadow copy %s from a previous run", id)
		}
	}
}

func hiddenCmd(ctx context.Context, exe string, args ...string) *exec.Cmd {
	return winsys.HiddenCmd(ctx, exe, args...)
}
