//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"offline.management/diskimager/internal/winsys"

	"offline.management/diskimager/internal/lineage"
)

// A system restored onto other hardware (or onto a new disk) fits itself
// to it on its first start there.

// machineUUID returns the SMBIOS system UUID, or "" if the firmware has
// none (all zeros or all ones).
func machineUUID() string { return smbiosSystem().UUID }

type sysInfo = winsys.SysInfo

func smbiosSystem() sysInfo { return winsys.SMBIOSSystem() }

func hardwareIDs() (machine, disk string) {
	machine = machineUUID()
	if _, d, err := systemDisk(); err == nil {
		disk = strings.TrimSpace(d.Serial)
		if disk == "" {
			disk = fmt.Sprintf("%s/%d", d.Model, d.Size)
		}
	}
	return machine, disk
}

const movedScript = `$ErrorActionPreference = 'Continue'
$ProgressPreference = 'SilentlyContinue'
try {
  $p = Get-Partition -DriveLetter C -ErrorAction Stop
  $max = (Get-PartitionSupportedSize -DriveLetter C -ErrorAction Stop).SizeMax
  if ($max - $p.Size -gt 1GB) {
    Resize-Partition -DriveLetter C -Size $max -ErrorAction Stop
    Write-Output ('NOTE extended C: from ' + [math]::Round($p.Size/1GB,1) + ' GB to ' + [math]::Round($max/1GB,1) + ' GB')
  } else { Write-Output 'NOTE C: already uses the space next to it' }
} catch { Write-Output ('NOTE extending C: failed: ' + $_.Exception.Message) }
$re = (reagentc /info) -join ' '
if ($re -match 'Windows RE status:\s+Enabled') {
  Write-Output 'NOTE Windows RE is enabled'
} else {
  $out = (reagentc /enable) -join ' '
  Write-Output ('NOTE enabling Windows RE: ' + $out)
}
Write-Output 'OK'
`

func fitPendingPath() string { return filepath.Join(dataDir(), "fit-pending") }

// fitToHardware runs after a restore onto a new machine or disk: it
// extends C: into the unallocated space a larger disk leaves after it,
// checks Windows RE, and on a new machine starts a new backup chain.
// It is recorded as pending, and runs at each service start until done.
func fitToHardware(lg func(string, ...any), newMachine bool) {
	if newMachine {
		lineage.Store{Dir: dataDir()}.Forget()
		markRename(lg)
	}
	if err := os.WriteFile(fitPendingPath(), []byte(time.Now().Format(time.RFC3339)), 0o600); err != nil {
		lg("new hardware: %v", err)
	}
	// The service starts the work (resumeFit) once the agent is up.
}

// resumeFit finishes a fit-to-hardware that a shutdown cut short.
func resumeFit(lg func(string, ...any)) {
	if _, err := os.Stat(fitPendingPath()); err != nil {
		return
	}
	go func() {
		// Windows' storage services may still be starting.
		time.Sleep(30 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		out, err := runPowerShellEnv(ctx, movedScript, nil)
		for _, l := range strings.Split(out, "\n") {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "NOTE ") {
				lg("new hardware: %s", strings.TrimPrefix(l, "NOTE "))
			}
		}
		if err != nil {
			lg("new hardware: %v", err)
			return
		}
		if replyLine(out, "OK") != "" {
			os.Remove(fitPendingPath())
		}
	}()
}
