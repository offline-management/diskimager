//go:build windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	"offline.management/diskimager/internal/uploadapi"
)

// Devices without a driver are those Device Manager shows with problem
// code 28 (CM_PROB_FAILED_INSTALL: "The drivers for this device are not
// installed"). Their hardware IDs, then compatible IDs, most specific
// first, are matched on the portal against approved driver packages.
const missingScript = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = [Text.Encoding]::UTF8
$devs = @(Get-CimInstance Win32_PnPEntity -Filter 'ConfigManagerErrorCode = 28' | ForEach-Object {
  $ids = @()
  if ($_.HardwareID) { $ids += @($_.HardwareID) }
  if ($_.CompatibleID) { $ids += @($_.CompatibleID) }
  [pscustomobject]@{ InstanceID = [string]$_.PNPDeviceID; Name = [string]$_.Name; Class = [string]$_.PNPClass; IDs = @($ids | ForEach-Object { [string]$_ }) } })
Write-Output ('JSON ' + (ConvertTo-Json -Compress -Depth 3 -InputObject @{ Devices = $devs }))
`

// findMissing lists this PC's devices that have no driver.
func findMissing(ctx context.Context) ([]uploadapi.MissingDevice, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := runPowerShellEnv(ctx, missingScript, nil)
	if err != nil {
		return nil, err
	}
	line := replyLine(out, "JSON ")
	if line == "" {
		return nil, fmt.Errorf("no reply from the device query: %s", strings.TrimSpace(out))
	}
	var got struct {
		Devices []struct {
			InstanceID, Name, Class string
			IDs                     []string
		}
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "JSON ")), &got); err != nil {
		return nil, fmt.Errorf("reading the device query's reply: %w", err)
	}
	var devs []uploadapi.MissingDevice
	for _, d := range got.Devices {
		if d.InstanceID == "" || len(d.IDs) == 0 {
			continue
		}
		name := d.Name
		if name == "" {
			name = "Unknown device"
		}
		devs = append(devs, uploadapi.MissingDevice{InstanceID: d.InstanceID, Name: name, Class: d.Class, HardwareIDs: d.IDs})
	}
	return devs, nil
}

var procImpersonateNamedPipeClient = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")

// pipeClientUser names the Windows account at the other end of pipe h
// (DOMAIN\user), for the record of who asked for a driver.
func pipeClientUser(h windows.Handle) string {
	// Impersonation changes the calling thread's token; keep the goroutine
	// on this thread until reverted.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := procImpersonateNamedPipeClient.Call(uintptr(h)); r == 0 {
		return ""
	}
	defer windows.RevertToSelf()
	var tok windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &tok); err != nil {
		return ""
	}
	defer tok.Close()
	u, err := tok.GetTokenUser()
	if err != nil {
		return ""
	}
	acct, dom, _, err := u.User.Sid.LookupAccount("")
	if err != nil {
		return u.User.Sid.String()
	}
	if dom != "" {
		return dom + `\` + acct
	}
	return acct
}

// pipeClientAdmin reports whether the pipe's client runs as a member of
// the Administrators group (elevated: an unelevated administrator's token
// has the group for deny only).
func pipeClientAdmin(h windows.Handle) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := procImpersonateNamedPipeClient.Call(uintptr(h)); r == 0 {
		return false
	}
	defer windows.RevertToSelf()
	var tok windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &tok); err != nil {
		return false
	}
	defer tok.Close()
	ba, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	ok, err := tok.IsMember(ba)
	return err == nil && ok
}

// usbRemovable reports whether the USB disk with this id is removable media.
func usbRemovable(id string) bool {
	for _, d := range usbDisks() {
		if d.ID == id {
			return d.Removable
		}
	}
	return false
}
