//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"offline.management/diskimager/internal/agent"
	"offline.management/diskimager/internal/pcname"
	"offline.management/diskimager/internal/uploadapi"
)

// A system restored onto another machine still carries the original PC's
// computer name. On its first start there DiskImager renames it ("PC-" and
// the new machine's BIOS serial number) and restarts it to apply the name,
// after the portal has recorded it and C: has been fitted to the new disk.
// A PC joined to an Active Directory domain is not renamed: that needs
// domain credentials.

var (
	procSetComputerNameExW    = kernel32.NewProc("SetComputerNameExW")
	procNetGetJoinInformation = windows.NewLazySystemDLL("netapi32.dll").NewProc("NetGetJoinInformation")
	procNetApiBufferFree      = windows.NewLazySystemDLL("netapi32.dll").NewProc("NetApiBufferFree")
)

const (
	computerNamePhysicalDnsHostname = 5
	netSetupDomainName              = 3
	renameRestartDelay              = 5 * time.Minute
)

func renamePendingPath() string { return filepath.Join(dataDir(), "rename-pending") }

// markRename records that this system must take a name of its own.
func markRename(lg func(string, ...any)) {
	if err := os.WriteFile(renamePendingPath(), nil, 0o600); err != nil {
		lg("rename: %v", err)
	}
}

func domainJoined() bool {
	var name *uint16
	var status uint32
	if r, _, _ := procNetGetJoinInformation.Call(0, uintptr(unsafe.Pointer(&name)), uintptr(unsafe.Pointer(&status))); r != 0 {
		return false
	}
	if name != nil {
		procNetApiBufferFree.Call(uintptr(unsafe.Pointer(name)))
	}
	return status == netSetupDomainName
}

// pendingComputerName is the host name Windows takes at its next restart,
// or "" if that is the current one.
func pendingComputerName() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\Tcpip\Parameters`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	next, _, err1 := k.GetStringValue("NV Hostname")
	cur, _, err2 := k.GetStringValue("Hostname")
	if err1 != nil || err2 != nil || next == "" || strings.EqualFold(next, cur) {
		return ""
	}
	return next
}

func setComputerName(name string) error {
	if r, _, err := procSetComputerNameExW.Call(computerNamePhysicalDnsHostname, uintptr(unsafe.Pointer(u16(name)))); r == 0 {
		return err.(syscall.Errno)
	}
	return nil
}

// resumeRename carries out (or finishes) a pending rename.
func resumeRename(lg func(string, ...any), a *agent.Agent) {
	b, err := os.ReadFile(renamePendingPath())
	if err != nil {
		return
	}
	target := strings.TrimSpace(string(b))
	active, _ := os.Hostname()
	if target == "" {
		if domainJoined() {
			lg("rename: this PC is joined to a domain; rename it with domain credentials (it still has the restored PC's name, %s)", active)
			os.Remove(renamePendingPath())
			return
		}
		serial := smbiosSystem().Serial
		target = pcname.For(serial)
		lg("rename: restored onto another machine (serial number %q): this PC will be named %s", serial, target)
		if err := os.WriteFile(renamePendingPath(), []byte(target), 0o600); err != nil {
			lg("rename: %v", err)
		}
	}
	if strings.EqualFold(active, target) {
		lg("rename: this PC is now named %s", target)
		os.Remove(renamePendingPath())
		return
	}
	if !strings.EqualFold(pendingComputerName(), target) {
		if err := setComputerName(target); err != nil {
			lg("rename: setting the name %s failed: %v", target, err)
			os.Remove(renamePendingPath())
			return
		}
		flushRegistry(lg)
		lg("rename: computer name set to %s (was %s); it applies at the restart", target, active)
	}
	go restartForRename(lg, a, active, target)
}

// restartForRename restarts Windows to apply the new name, once the portal
// has heard of it, C: has been fitted and no backup is running.
func restartForRename(lg func(string, ...any), a *agent.Agent, old, target string) {
	deadline := time.Now().Add(20 * time.Minute)
	for time.Now().Before(deadline) {
		st := a.Status()
		_, fitting := os.Stat(fitPendingPath())
		if st.Registered && st.Connected && fitting != nil && st.Status.State != uploadapi.DeviceImaging && st.Status.Updating == "" {
			break
		}
		time.Sleep(15 * time.Second)
	}
	if st := a.Status(); st.Status.State == uploadapi.DeviceImaging {
		lg("rename: a backup is running; the restart to apply %s waits for the next start", target)
		return
	}
	msg := "This PC was restored from " + old + "'s backup and renamed to " + target +
		". It restarts in 5 minutes to apply the new name. Save your work."
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(os.Getenv("SystemRoot"), "System32", "shutdown.exe"),
		"/r", "/t", "300", "/d", "p:4:2", "/c", msg)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		lg("rename: scheduling the restart failed: %v %s", err, strings.TrimSpace(string(out)))
		return
	}
	lg("rename: restarting in %s to apply the name %s", renameRestartDelay, target)
}
