//go:build windows

package main

import (
	"context"
	"errors"
	"time"

	"offline.management/diskimager/internal/agent"
	"offline.management/diskimager/internal/uploadapi"
	"offline.management/diskimager/internal/winsys"
)

// restartComputer restarts Windows in 15 seconds (CommandRestart), as a
// planned restart with a reason, so it shows as such in the event log.
//
// For a reload (arg RestartRestore) the PC is to start its restore system,
// where the armed reload is waiting. First choice: the restore system made
// on its own disk, as travel mode does (travel.go): no stick, no network
// boot server, and BitLocker does not ask. That takes a few minutes, so
// it goes on after this returns. If it can't be made, the next start,
// once, is from the network (most PCs try their disk first); if that
// can't be set either, the PC restarts anyway and the log says why, so the
// technician knows to use the restore stick or the boot menu.
func restartComputer(a *agent.Agent, arg string, logf func(string, ...any)) error {
	if arg != uploadapi.RestartRestore && arg != uploadapi.RestartRestoreBackup {
		return shutdownRestart()
	}
	travelJob.mu.Lock()
	busy := travelJob.s.Running
	travelJob.mu.Unlock()
	if busy {
		return errors.New("travel mode is running on this PC")
	}
	show := func(what string) {
		logf("reload: %s", what)
		if a != nil {
			a.ShowTask(uploadapi.ReloadTask + what)
		}
	}
	go func() {
		if a != nil {
			defer a.Hold()() // no update of DiskImager between the steps
		}
		// With a backup first: what is on the PC now is kept before the
		// image replaces it. No backup, no reload.
		if arg == uploadapi.RestartRestoreBackup {
			show("backing up what is on it now")
			if a == nil {
				logf("reload: stopped: no backup is possible here; nothing was changed")
				return
			}
			if _, err := backupAndWait(a); err != nil {
				logf("reload: stopped: %v", err)
				a.ShowTask("Reload stopped: " + err.Error())
				time.AfterFunc(10*time.Minute, func() { a.ShowTask("") })
				return
			}
		}
		show("making its restore system (a few minutes)")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		err := reloadFromDisk(ctx, logf)
		if err == nil {
			show("restarting into its restore system")
			return
		}
		logf("reload: the restore system on this PC's disk could not be used (%v); trying the network", err)
		cleanTravelBoot(logf)
		nctx, ncancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ncancel()
		if err := bootNextNetwork(nctx); err != nil {
			logf("reload: restarting, but not from the network: %v. Start the PC from its restore stick.", err)
		}
		show("restarting")
		if err := shutdownRestart(); err != nil {
			logf("reload: restart: %v", err)
		}
	}()
	return nil
}

// reloadFromDisk makes the restore system on this PC's disk, chooses it
// for the next start, once, and restarts.
func reloadFromDisk(ctx context.Context, logf func(string, ...any)) error {
	if err := makeTravelBoot(ctx, logf); err != nil {
		return err
	}
	if out, err := winsys.PowerShellLines(ctx, travelArmScript, []string{"OM_DST=" + travelDir()}, func(string) {}); err != nil {
		return errors.New("the next start could not be set: " + lastScriptLine(out))
	}
	return shutdownRestart()
}

func shutdownRestart() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return winsys.HiddenCmd(ctx, winsys.System32("shutdown.exe"), "/r", "/t", "15", "/d", "p:4:1",
		"/c", "offline.management: restart requested from the portal").Run()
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
