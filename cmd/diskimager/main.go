//go:build windows

// Command diskimager creates a full image of the disk that holds the running
// Windows installation, for later restoration to the same disk.
package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

const (
	appName    = "DiskImager"
	appTitle   = "Disk Imager"
	appVersion = "0.18.4"
	minBuild   = 26100 // Windows 11 24H2
)

// Set at build time (-ldflags "-X main.cloudURL=... -X main.cloudPin=...").
// With a cloudURL, an empty destination uploads to the portal.
var (
	cloudURL string
	cloudPin string
	// releaseKey verifies automatic upgrades (base64 Ed25519); without it
	// this build never upgrades itself.
	releaseKey string
)

func main() {
	cmd := ""
	if len(os.Args) > 1 {
		cmd = strings.ToLower(strings.TrimLeft(os.Args[1], "-/"))
	}
	switch cmd {
	case "usb":
		runUSBUI()
	case "capture-file":
		// Headless backup to a file (Clean Install's copy of the original
		// Windows on its stick).
		if len(os.Args) != 3 {
			os.Exit(2)
		}
		os.Exit(runCaptureFile(os.Args[2]))
	case "service":
		runService()
	case "tray":
		trayHandedOver = len(os.Args) > 2 && os.Args[2] == "handover"
		runTray()
	case "upgrade-helper":
		if len(os.Args) == 4 && windows.GetCurrentProcessToken().IsElevated() {
			runUpgradeHelper(os.Args[2], os.Args[3])
		}
	case "standalone":
		// The original window: image to a file or a dimgserver.
		if elevate(os.Args[1:]) {
			runUI()
		}
	case "install":
		fs := flag.NewFlagSet("install", flag.ContinueOnError)
		quiet := fs.Bool("quiet", false, "no messages (for deployment tools)")
		token := fs.String("token", "", "enrollment token (normally built into a signed-in download)")
		fs.Parse(os.Args[2:])
		if *quiet && !windows.GetCurrentProcessToken().IsElevated() {
			os.Exit(5) // access denied
		}
		if elevate(os.Args[1:]) {
			runInstall(*quiet, *token)
		}
	case "uninstall":
		if elevate(os.Args[1:]) {
			lg := newLogger(filepath.Join(os.TempDir(), "DiskImager-install.log"))
			err := uninstall(lg)
			lg.Close()
			if err != nil {
				messageBox(0, "DiskImager could not be removed:\n\n"+err.Error(), appTitle, mbIconError)
			} else {
				messageBox(0, "DiskImager was removed from this PC.", appTitle, mbIconInfo)
			}
		}
	case "":
		self, _ := os.Executable()
		if isInstalled() && samePath(self, installedExe()) {
			runTray()
			return
		}
		// A downloaded copy: install it, or upgrade the installed one.
		if elevate([]string{"install"}) {
			runInstall(false, "")
		}
	default:
		messageBox(0, "Usage: DiskImager.exe [install [-quiet] | uninstall | standalone | usb]", appTitle, mbIconInfo)
	}
}

// elevate reports whether the process is elevated. If it is not, it starts
// an elevated copy with args (asking via UAC) and returns false.
func elevate(args []string) bool {
	if windows.GetCurrentProcessToken().IsElevated() {
		return true
	}
	exe, _ := os.Executable()
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = syscall.EscapeArg(a)
	}
	if err := windows.ShellExecute(0, u16("runas"), u16(exe), u16(strings.Join(quoted, " ")), nil, syscall.SW_SHOWNORMAL); err != nil {
		messageBox(0, "DiskImager needs administrator rights for this, once.", appTitle, mbIconWarning)
	}
	return false
}

func runInstall(quiet bool, token string) {
	lg := newLogger(filepath.Join(os.TempDir(), "DiskImager-install.log"))
	err := install(quiet, token, lg)
	if err != nil {
		lg.Printf("FAILED: %v", err)
	}
	lg.Close()
	switch {
	case err != nil && quiet:
		os.Exit(1)
	case err != nil:
		messageBox(0, "DiskImager could not be installed:\n\n"+err.Error(), appTitle, mbIconError)
	case !quiet:
		messageBox(0, "DiskImager is installed and runs in the background.\n\n"+
			"Its icon is in the notification area (click ^ next to the clock if you don't see it). "+
			"Right-click it for this PC's machine code and status.", appTitle, mbIconInfo)
	}
}
