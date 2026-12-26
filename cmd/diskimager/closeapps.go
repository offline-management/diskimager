package main

import (
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Closing the person's programs before travel mode starts: what they hold
// unsaved would be missing from the backup, and is gone at the wipe.

var (
	procEnumWindows        = user32.NewProc("EnumWindows")
	procIsWindowVisible    = user32.NewProc("IsWindowVisible")
	procGetWindowThreadPID = user32.NewProc("GetWindowThreadProcessId")
	procGetWindowLongW     = user32.NewProc("GetWindowLongW")
	procGetWindow          = user32.NewProc("GetWindow")
	procGetClassNameW      = user32.NewProc("GetClassNameW")
	procDwmGetWindowAttr   = windows.NewLazySystemDLL("dwmapi.dll").NewProc("DwmGetWindowAttribute")
)

type openApp struct {
	hwnd  uintptr
	pid   uint32
	title string
}

// openApps are the programs with a window on the desktop: what a person
// would call open. Not this program, the desktop itself or the taskbar.
func openApps() []openApp {
	var apps []openApp
	self := windows.GetCurrentProcessId()
	cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		if v, _, _ := procIsWindowVisible.Call(hwnd); v == 0 {
			return 1
		}
		if owner, _, _ := procGetWindow.Call(hwnd, 4 /* GW_OWNER */); owner != 0 {
			return 1
		}
		if ex, _, _ := procGetWindowLongW.Call(hwnd, ^uintptr(19) /* GWL_EXSTYLE */); ex&0x80 /* a tool window */ != 0 {
			return 1
		}
		var cloaked uint32 // a window Windows keeps but does not show (suspended store apps)
		procDwmGetWindowAttr.Call(hwnd, 14, uintptr(unsafe.Pointer(&cloaked)), 4)
		var pid uint32
		procGetWindowThreadPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		cls := make([]uint16, 64)
		procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&cls[0])), uintptr(len(cls)))
		title := strings.TrimSpace(getText(hwnd))
		switch windows.UTF16ToString(cls) {
		case "Progman", "WorkerW", "Shell_TrayWnd", "Shell_SecondaryTrayWnd":
			return 1 // the desktop and the taskbar: closing them asks to shut Windows down
		}
		if cloaked != 0 || pid == self || title == "" {
			return 1
		}
		apps = append(apps, openApp{hwnd, pid, title})
		return 1
	})
	procEnumWindows.Call(cb, 0)
	return apps
}

// closeApps asks every open program to close, as its own close button
// does, so each offers to save what is unsaved. It returns the titles of
// the windows still open after wait.
func closeApps(wait time.Duration) []string {
	for _, a := range openApps() {
		procPostMessageW.Call(a.hwnd, 0x0010 /* WM_CLOSE */, 0, 0)
	}
	end := time.Now().Add(wait)
	var left []openApp
	for {
		if left = openApps(); len(left) == 0 || time.Now().After(end) {
			break
		}
		time.Sleep(time.Second)
	}
	seen := map[string]bool{}
	var titles []string
	for _, a := range left {
		if !seen[a.title] {
			seen[a.title] = true
			titles = append(titles, a.title)
		}
	}
	sort.Strings(titles)
	return titles
}

// killApps ends the programs that still have a window open, unsaved work
// and all. It returns the titles of those it could not end (programs run
// as administrator).
func killApps() []string {
	var kept []string
	done := map[uint32]bool{}
	for _, a := range openApps() {
		if done[a.pid] {
			continue
		}
		done[a.pid] = true
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, a.pid)
		if err != nil {
			kept = append(kept, a.title)
			continue
		}
		if windows.TerminateProcess(h, 1) != nil {
			kept = append(kept, a.title)
		}
		windows.CloseHandle(h)
	}
	return kept
}

// closeForTravel closes the person's programs and reports whether travel
// mode may go on: yes when all are closed, or when the person chose to
// close the rest without saving.
func closeForTravel() bool {
	left := closeApps(20 * time.Second)
	if len(left) == 0 {
		return true
	}
	if len(left) > 8 {
		left = append(left[:8], "…")
	}
	if messageBox(0, "These programs are still open, perhaps asking whether to save:\n\n    "+strings.Join(left, "\n    ")+
		"\n\nSave your work in them and choose No, then start travel mode again.\n\nOr close them now WITHOUT saving?", appTitle+" travel mode",
		mbYesNo|mbIconWarning|0x100|0x10000|0x40000) != idYes {
		return false
	}
	if kept := killApps(); len(kept) > 0 {
		messageBox(0, "Could not close:\n\n    "+strings.Join(kept, "\n    ")+"\n\nClose it yourself, then start travel mode again.", appTitle+" travel mode", mbIconWarning|0x10000|0x40000)
		return false
	}
	return true
}
