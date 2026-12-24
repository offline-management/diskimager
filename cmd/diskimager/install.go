//go:build windows

package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
	"offline.management/diskimager/internal/winsys"

	"offline.management/diskimager/internal/agent"
)

const (
	serviceName    = "DiskImager"
	serviceDisplay = "offline.management DiskImager"
	runKeyPath     = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValue       = "DiskImagerTray"
	enrollMagic    = "OMENROL1"
)

// installDir is where the service's copy of the exe lives.
func installDir() string {
	pf := os.Getenv("ProgramFiles")
	if pf == "" {
		pf = `C:\Program Files`
	}
	return filepath.Join(pf, "offline.management")
}

func installedExe() string { return filepath.Join(installDir(), "DiskImager.exe") }

// dataDir holds the service's identity and logs; only SYSTEM and
// administrators can read it.
func dataDir() string {
	pd := os.Getenv("ProgramData")
	if pd == "" {
		pd = `C:\ProgramData`
	}
	return filepath.Join(pd, "offline.management")
}

func statePath() string { return filepath.Join(dataDir(), "state.json") }

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func isInstalled() bool {
	_, err := os.Stat(installedExe())
	return err == nil
}

// readEnrollTag returns the enrollment token appended to a signed-in
// download, if any.
func readEnrollTag(exe string) string {
	tok, _ := enrollTag(exe)
	return tok
}

// enrollTag returns the appended enrollment token and the tag's length in
// bytes (0 if there is none).
func enrollTag(exe string) (string, int64) {
	f, err := os.Open(exe)
	if err != nil {
		return "", 0
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() < 12 {
		return "", 0
	}
	tail := make([]byte, 12)
	if _, err := f.ReadAt(tail, st.Size()-12); err != nil || string(tail[4:]) != enrollMagic {
		return "", 0
	}
	n := int64(binary.LittleEndian.Uint32(tail[:4]))
	if n <= 0 || n > 4096 || n > st.Size()-12 {
		return "", 0
	}
	js := make([]byte, n)
	if _, err := f.ReadAt(js, st.Size()-12-n); err != nil {
		return "", 0
	}
	var tag struct {
		EnrollToken string `json:"enrollToken"`
	}
	json.Unmarshal(js, &tag)
	return tag.EnrollToken, n + 12
}

// secureDataDir creates the data directory readable only by SYSTEM and
// administrators.
func secureDataDir() error { return winsys.SecureDir(dataDir()) }

func copyFile(src, dst string) error { return winsys.CopyFile(src, dst) }

// removeOldCopies deletes exes renamed by earlier upgrades once they are no
// longer running.
func removeOldCopies() {
	old, _ := filepath.Glob(installedExe() + ".old-*")
	for _, f := range old {
		os.Remove(f)
	}
}

func stopService(s *mgr.Service) error {
	st, err := s.Query()
	if err != nil || st.State == svc.Stopped {
		return err
	}
	if _, err := s.Control(svc.Stop); err != nil {
		return err
	}
	for deadline := time.Now().Add(40 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		if st, err := s.Query(); err == nil && st.State == svc.Stopped {
			return nil
		}
	}
	return errors.New("the DiskImager service did not stop")
}

// install installs or upgrades the service and the tray icon. It needs
// administrator rights.
func install(quiet bool, tokenArg string, lg *logger) error {
	if cloudURL == "" {
		return errors.New("this copy of DiskImager has no offline.management address built in")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	token := tokenArg
	if token == "" {
		token = readEnrollTag(self)
	}
	lg.Printf("installing %s %s from %s (enrollment token: %v)", appName, appVersion, self, token != "")
	if err := secureDataDir(); err != nil {
		return fmt.Errorf("creating %s: %w", dataDir(), err)
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("opening the service manager: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err == nil {
		lg.Printf("stopping the installed service")
		if err := stopService(s); err != nil {
			s.Close()
			return err
		}
	}
	if err := os.MkdirAll(installDir(), 0o755); err != nil {
		return err
	}
	if !samePath(self, installedExe()) {
		if err := copyFile(self, installedExe()); err != nil {
			return fmt.Errorf("copying DiskImager to %s: %w", installDir(), err)
		}
	}
	// The installed copy keeps no enrollment token: Program Files is
	// readable by every user, and the token goes to the protected state.
	if _, n := enrollTag(installedExe()); n > 0 {
		if st, err := os.Stat(installedExe()); err == nil {
			if err := os.Truncate(installedExe(), st.Size()-n); err != nil {
				return fmt.Errorf("removing the enrollment token from %s: %w", installedExe(), err)
			}
		}
	}
	if token != "" {
		st, err := agent.LoadState(statePath())
		if err != nil {
			st = &agent.State{}
		}
		st.EnrollToken = token
		if err := agent.SaveState(statePath(), st); err != nil {
			return err
		}
	}
	binPath := installedExe()
	if s == nil {
		s, err = m.CreateService(serviceName, binPath, mgr.Config{
			DisplayName:      serviceDisplay,
			Description:      "Backs up this PC's system disk to offline.management when asked to by the PC's account or its user.",
			StartType:        mgr.StartAutomatic,
			DelayedAutoStart: true,
		}, "service")
		if err != nil {
			return fmt.Errorf("creating the service: %w", err)
		}
	} else {
		cfg, err := s.Config()
		if err == nil {
			cfg.BinaryPathName = fmt.Sprintf(`"%s" service`, binPath)
			cfg.StartType = mgr.StartAutomatic
			cfg.DelayedAutoStart = true
			if err := s.UpdateConfig(cfg); err != nil {
				return err
			}
		}
	}
	defer s.Close()
	s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 2 * time.Minute},
	}, 24*60*60)
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, runKeyPath, registry.SET_VALUE)
	if err == nil {
		k.SetStringValue(runValue, fmt.Sprintf(`"%s" tray`, binPath))
		k.Close()
	}
	// Put the service's registration on disk now: the first backup may
	// start within seconds, and Windows writes the registry lazily.
	flushRegistry(lg.Printf)
	if err := s.Start(); err != nil {
		return fmt.Errorf("starting the service: %w", err)
	}
	lg.Printf("service started")
	if !quiet {
		// Start the tray icon as the signed-in user, not elevated.
		windows.ShellExecute(0, u16("open"), u16("explorer.exe"), u16(`"`+binPath+`"`), nil, windows.SW_SHOWNORMAL)
	}
	return nil
}

func uninstall(lg *logger) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	if s, err := m.OpenService(serviceName); err == nil {
		stopService(s)
		if err := s.Delete(); err != nil {
			s.Close()
			return err
		}
		s.Close()
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, runKeyPath, registry.SET_VALUE); err == nil {
		k.DeleteValue(runValue)
		k.Close()
	}
	// Forget the PC's identity; the exe stays until the tray icons close.
	os.Remove(statePath())
	lg.Printf("uninstalled")
	return nil
}

// trayRegistered reports whether the tray is still meant to run (false
// after an uninstall).
func trayRegistered() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, runKeyPath, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue(runValue)
	return err == nil
}
