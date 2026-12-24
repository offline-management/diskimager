//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows/svc/mgr"

	"offline.management/diskimager/internal/agent"
	"offline.management/diskimager/internal/cloud"
)

const (
	detachedProcess       = 0x00000008
	createNewProcessGroup = 0x00000200
	healthTimeout         = 4 * time.Minute
)

func updateDir() string { return filepath.Join(dataDir(), "updates") }

// applyUpgrade starts the helper that swaps in the downloaded exe. The
// helper is a copy of the running (known-good) exe, so a broken new
// version cannot break its own rollback.
func applyUpgrade(newExe, version string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	helper := filepath.Join(updateDir(), "upgrade-helper-"+version+".exe")
	if err := plainCopy(self, helper); err != nil {
		return fmt.Errorf("preparing the upgrade: %w", err)
	}
	cmd := exec.Command(helper, "upgrade-helper", newExe, version)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess | createNewProcessGroup, HideWindow: true}
	return cmd.Start()
}

func plainCopy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// runUpgradeHelper replaces the installed exe with newExe, restarts the
// service, and rolls back if the new version does not come up.
func runUpgradeHelper(newExe, version string) {
	lg := &rotatingLog{Path: filepath.Join(dataDir(), "logs", "upgrade.log")}
	start := time.Now()
	lg.Printf("upgrade %s -> %s starting", appVersion, version)
	fail := func(format string, args ...any) {
		reason := fmt.Sprintf(format, args...)
		lg.Printf("upgrade to %s failed: %s", version, reason)
		if st, err := agent.LoadState(statePath()); err == nil {
			st.FailedUpgrade = &agent.Failed{Version: version, At: time.Now(), Reason: reason}
			agent.SaveState(statePath(), st)
		}
	}
	m, err := mgr.Connect()
	if err != nil {
		lg.Printf("service manager: %v", err)
		return
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		lg.Printf("service: %v", err)
		return
	}
	defer s.Close()
	backup := installedExe() + ".prev"
	if err := plainCopy(installedExe(), backup); err != nil {
		lg.Printf("backing up the installed exe: %v", err)
		return
	}
	if err := stopService(s); err != nil {
		lg.Printf("stopping: %v", err)
		s.Start()
		return
	}
	if err := copyFile(newExe, installedExe()); err != nil {
		fail("installing the new exe: %v", err)
		s.Start()
		return
	}
	if err := s.Start(); err != nil {
		lg.Printf("starting the new version: %v", err)
	}
	// Wait for the new version to talk to the portal.
	for deadline := time.Now().Add(healthTimeout); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		if st, err := agent.LoadState(statePath()); err == nil && st.HealthyVersion == version && st.HealthyAt.After(start) {
			lg.Printf("upgrade to %s succeeded", version)
			os.Remove(newExe)
			return
		}
	}
	// Not healthy. If the portal is unreachable from here too, the network
	// is to blame and the new version stays; otherwise roll back.
	if !portalReachable() {
		lg.Printf("%s has not checked in, but the portal is unreachable; keeping it", version)
		return
	}
	lg.Printf("%s did not check in within %s; rolling back to %s", version, healthTimeout, appVersion)
	stopService(s)
	if err := copyFile(backup, installedExe()); err != nil {
		lg.Printf("ROLLBACK FAILED: %v", err)
	}
	fail("the new version did not start correctly; rolled back to %s", appVersion)
	s.Start()
}

func portalReachable() bool {
	c, err := cloud.New(cloudURL, cloudPin)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _, err = c.Download(ctx, "/api/v1/releases/amd64/latest", io.Discard)
	return err == nil || !isNetErr(err)
}

// isNetErr reports whether err means no answer at all (as opposed to an
// HTTP error status, which proves the portal is up).
func isNetErr(err error) bool {
	return err != nil && !strings.Contains(err.Error(), "server replied")
}
