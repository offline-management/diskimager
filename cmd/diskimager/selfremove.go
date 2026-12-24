//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"
)

// removeSelf uninstalls DiskImager from inside its own service, as asked
// from the website (the PC was removed there): the service is marked for
// deletion (Windows deletes it when it stops), the tray's start-up entry
// goes (each tray closes within 30 s), the PC's identity and downloads
// go, and a helper deletes the program and data folders once both have
// stopped. stop ends the service.
func removeSelf(logf func(string, ...any), stop func()) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	s, err := m.OpenService(serviceName)
	if err != nil {
		m.Disconnect()
		return fmt.Errorf("opening the service: %w", err)
	}
	err = s.Delete()
	s.Close()
	m.Disconnect()
	if err != nil {
		return fmt.Errorf("deleting the service: %w", err)
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, runKeyPath, registry.SET_VALUE); err == nil {
		k.DeleteValue(runValue)
		k.Close()
	}
	// From here on the PC has no identity: nothing registers it again.
	os.Remove(statePath())
	os.RemoveAll(updateDir())
	os.RemoveAll(restoreUSBDir())
	logf("uninstalling: the service and the tray start-up entry are removed; the folders follow in about a minute")

	// The exe is in use until the service and the trays stop: a helper
	// that outlives the service deletes the folders after a minute, and
	// Windows deletes whatever is left at the next restart.
	prog, data := installDir(), dataDir()
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:       fmt.Sprintf(`cmd.exe /d /c "ping -n 61 127.0.0.1 >nul & rd /s /q "%s" & rd /s /q "%s""`, prog, data),
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
	}
	if err := cmd.Start(); err != nil {
		logf("uninstalling: cannot start the folder cleanup: %v", err)
	} else {
		cmd.Process.Release()
	}
	for _, p := range []string{installedExe(), prog} {
		if from, err := windows.UTF16PtrFromString(p); err == nil {
			windows.MoveFileEx(from, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT)
		}
	}
	stop()
	return nil
}
