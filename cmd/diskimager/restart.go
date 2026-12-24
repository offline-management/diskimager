//go:build windows

package main

import (
	"context"
	"errors"
	"time"

	"offline.management/diskimager/internal/uploadapi"
	"offline.management/diskimager/internal/winsys"
)

// restartComputer restarts Windows in 15 seconds (CommandRestart), as a
// planned restart with a reason, so it shows as such in the event log.
// For a reload (arg RestartRestore) the next start, once, is from the
// network, where the armed PC gets the restore system: most PCs try their
// disk first. If that can't be set, the PC restarts anyway and the error
// says why, so the technician knows to use the boot menu.
func restartComputer(arg string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var netErr error
	if arg == uploadapi.RestartRestore {
		netErr = bootNextNetwork(ctx)
	}
	if err := winsys.HiddenCmd(ctx, winsys.System32("shutdown.exe"), "/r", "/t", "15", "/d", "p:4:1",
		"/c", "offline.management: restart requested from the portal").Run(); err != nil {
		return err
	}
	if netErr != nil {
		return errors.New("restarting, but not from the network: " + netErr.Error())
	}
	return nil
}

// bootNextNetwork sets the firmware's BootNext to its IPv4 network entry.
func bootNextNetwork(ctx context.Context) error {
	bcd := winsys.System32("bcdedit.exe")
	out, err := winsys.HiddenCmd(ctx, bcd, "/enum", "firmware").Output()
	if err != nil {
		return errors.New("reading the firmware's boot entries: " + err.Error())
	}
	id := winsys.NetworkBootEntry(string(out))
	if id == "" {
		return errors.New("this PC has no network boot entry (turn on network boot in its firmware)")
	}
	if out, err := winsys.HiddenCmd(ctx, bcd, "/set", "{fwbootmgr}", "bootsequence", id).CombinedOutput(); err != nil {
		return errors.New("setting the next start to the network: " + string(out))
	}
	return nil
}
