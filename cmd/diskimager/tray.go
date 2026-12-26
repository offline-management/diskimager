//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"offline.management/diskimager/internal/uploadapi"
)

var (
	shell32                 = windows.NewLazySystemDLL("shell32.dll")
	procShellNotifyIconW    = shell32.NewProc("Shell_NotifyIconW")
	procCreatePopupMenu     = user32.NewProc("CreatePopupMenu")
	procAppendMenuW         = user32.NewProc("AppendMenuW")
	procTrackPopupMenu      = user32.NewProc("TrackPopupMenu")
	procDestroyMenu         = user32.NewProc("DestroyMenu")
	procSetMenuDefaultItem  = user32.NewProc("SetMenuDefaultItem")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
	procPostMessageW        = user32.NewProc("PostMessageW")
	procRegisterWindowMsgW  = user32.NewProc("RegisterWindowMessageW")
)

const (
	nimAdd    = 0
	nimModify = 1
	nimDelete = 2
	nifMsg    = 0x01
	nifIcon   = 0x02
	nifTip    = 0x04
	nifInfo   = 0x10
	niifInfo  = 0x01
	niifError = 0x03

	mfString    = 0x0000
	mfGrayed    = 0x0001
	mfSeparator = 0x0800
	tpmRetCmd   = 0x0100
	tpmRightBtn = 0x0002

	wmNull       = 0x0000
	wmLButtonUp  = 0x0202
	wmRButtonUp  = 0x0205
	wmTrayIcon   = wmUser + 1
	wmTrayStatus = wmUser + 2
	wmTrayNotice = wmUser + 3

	menuBackup = 1
	menuOpen   = 2
	menuHide   = 3
	menuCopy   = 5
	menuSite   = 4
	menuUSB    = 6
	menuTravel = 7
	menuDriver = 100 // + index of the suggestion

	ninBalloonUserClick = wmUser + 5
	mbIconQuestion      = 0x20
)

type notifyIconData struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         windows.GUID
	hBalloonIcon     uintptr
}

type point struct{ x, y int32 }

type trayApp struct {
	hwnd           uintptr
	nid            notifyIconData
	taskbarCreated uintptr

	travelSaid string // the travel step last announced

	mu       sync.Mutex
	status   *pipeResponse
	err      error
	inFlight atomic.Bool

	seen         bool // first status received
	wasImaging   bool
	lastFinished time.Time
	tip          string
	icon         uintptr // the icon resource shown
	checkedRun   time.Time
	offered      map[string]bool // driver suggestions already announced
	usbSeen      string          // the restore stick write last announced (state + time)
	asking       atomic.Bool     // a driver dialog is open
	notice       [2]string       // title, text: shown by the UI thread (wmTrayNotice)
}

var tray trayApp

func copyUTF16(dst []uint16, s string) {
	u := u16z(s)
	if len(u) > len(dst) {
		u = u[:len(dst)-1]
		u = append(u, 0)
	}
	copy(dst, u)
}

var (
	trayMutex      windows.Handle
	trayHandedOver bool // started by another tray after an upgrade
)

func runTray() {
	runtime.LockOSThread()
	// An old tray hands over after an upgrade; give it a moment to exit.
	var err error
	for i := 0; ; i++ {
		trayMutex, err = windows.CreateMutex(nil, false, u16(`Local\offline.management-diskimager-tray`))
		if err != windows.ERROR_ALREADY_EXISTS {
			break
		}
		windows.CloseHandle(trayMutex)
		if i == 10 {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	defer func() {
		if trayMutex != 0 {
			windows.CloseHandle(trayMutex)
		}
	}()

	hInst, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	icon, _, _ := procLoadIconW.Call(hInst, 1)
	if icon == 0 {
		icon, _, _ = procLoadIconW.Call(0, idiApp)
	}
	className := u16("DiskImagerTray")
	wc := wndClassEx{lpfnWndProc: windows.NewCallback(trayProc), hInstance: hInst, hIcon: icon, lpszClassName: className}
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	tray.hwnd, _, _ = procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(u16("DiskImager"))),
		wsOverlapped, 0, 0, 0, 0, 0, 0, hInst, 0)
	if tray.hwnd == 0 {
		return
	}
	tray.taskbarCreated, _, _ = procRegisterWindowMsgW.Call(uintptr(unsafe.Pointer(u16("TaskbarCreated"))))
	tray.nid = notifyIconData{hWnd: tray.hwnd, uID: 1, uFlags: nifMsg | nifIcon | nifTip, uCallbackMessage: wmTrayIcon, hIcon: icon}
	tray.nid.cbSize = uint32(unsafe.Sizeof(tray.nid))
	copyUTF16(tray.nid.szTip[:], "DiskImager: connecting…")
	tray.addIcon()
	procSetTimer.Call(tray.hwnd, timerID, 2000, 0)
	tray.refresh()

	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	tray.nid.uFlags = 0
	procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&tray.nid)))
}

func (t *trayApp) addIcon() {
	t.nid.uFlags = nifMsg | nifIcon | nifTip
	procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&t.nid)))
}

// The tray icon's colour says how the PC is doing. The numbers are the
// icon resources in winres/winres.json (1 is the program's own icon).
const (
	iconGreen  = 2 // the last backup succeeded
	iconBlue   = 3 // working: backing up, or updating
	iconIndigo = 4 // waiting: connecting, or no backup yet
	iconOrange = 5 // needs someone: offline, not claimed, service stopped, last backup failed
)

// statusIcon picks the colour for the status statusLine describes.
func statusIcon(r *pipeResponse, err error) uintptr {
	switch {
	case err != nil:
		return iconOrange
	case r.Status.Updating != "":
		return iconBlue
	case !r.Registered:
		return iconIndigo
	}
	st := r.Status
	switch {
	case st.State == uploadapi.DeviceImaging && st.WaitingClaim:
		return iconOrange
	case st.State == uploadapi.DeviceImaging:
		return iconBlue
	case !r.Connected && r.Error != "":
		return iconOrange
	case st.Last != nil && st.Last.OK:
		return iconGreen
	case st.Last != nil:
		return iconOrange
	}
	return iconIndigo
}

// setIcon shows icon resource id (the icon stays as it is if the program
// has no such resource).
func (t *trayApp) setIcon(id uintptr) {
	if id == t.icon {
		return
	}
	hInst, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	h, _, _ := procLoadIconW.Call(hInst, id)
	if h == 0 {
		return
	}
	t.icon = id
	t.nid.hIcon = h
	t.nid.uFlags = nifIcon
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&t.nid)))
}

func (t *trayApp) setTip(s string) {
	if s == t.tip {
		return
	}
	t.tip = s
	copyUTF16(t.nid.szTip[:], s)
	t.nid.uFlags = nifTip
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&t.nid)))
}

func (t *trayApp) balloon(title, text string, isErr bool) {
	copyUTF16(t.nid.szInfoTitle[:], title)
	copyUTF16(t.nid.szInfo[:], text)
	t.nid.dwInfoFlags = niifInfo
	if isErr {
		t.nid.dwInfoFlags = niifError
	}
	t.nid.uFlags = nifInfo
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&t.nid)))
}

// refresh asks the service for its status in the background.
func (t *trayApp) refresh() {
	if !t.inFlight.CompareAndSwap(false, true) {
		return
	}
	go func() {
		r, err := askService("status")
		t.mu.Lock()
		t.status, t.err = r, err
		t.mu.Unlock()
		t.inFlight.Store(false)
		procPostMessageW.Call(t.hwnd, wmTrayStatus, 0, 0)
	}()
}

func trayProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch {
	case msg == wmTimer:
		tray.refresh()
		if time.Since(tray.checkedRun) > 30*time.Second {
			tray.checkedRun = time.Now()
			if !trayRegistered() { // uninstalled
				procDestroyWindow.Call(hwnd)
			}
		}
		return 0
	case msg == wmTrayStatus:
		tray.update()
		return 0
	case msg == wmTrayNotice:
		tray.mu.Lock()
		n := tray.notice
		tray.mu.Unlock()
		if n[0] != "" {
			tray.balloon(n[0], n[1], false)
		}
		return 0
	case msg == wmTrayIcon:
		switch lParam {
		case wmLButtonUp:
			// The one obvious action: this PC's page (no sign-in needed),
			// where its code and state are shown in plain words.
			if !tray.openOwnPage() {
				tray.menu()
			}
		case wmRButtonUp:
			tray.menu()
		case ninBalloonUserClick:
			tray.offerDriver(-1)
		}
		return 0
	case msg == wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	case tray.taskbarCreated != 0 && msg == tray.taskbarCreated:
		tray.addIcon() // Explorer restarted
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

func statusLine(r *pipeResponse, err error) string {
	switch {
	case err != nil:
		return "The DiskImager service is not running"
	case r.Status.Updating != "":
		return "Updating DiskImager to " + r.Status.Updating + "…"
	case !r.Registered:
		return "Connecting to offline.management…"
	}
	st := r.Status
	if st.State == uploadapi.DeviceImaging {
		if st.WaitingClaim {
			return "Paused: claim this PC to continue"
		}
		if st.Busy || st.Total == 0 {
			return st.Phase + "…"
		}
		return fmt.Sprintf("Backing up: %d%% (%s of %s)", st.Done*100/st.Total, humanBytes(st.Done), humanBytes(st.Total))
	}
	if !r.Connected && r.Error != "" {
		return "Offline: cannot reach offline.management"
	}
	if l := st.Last; l != nil {
		if l.OK {
			return "Last backup: " + l.Finished.Local().Format("Jan 2 15:04") + ", succeeded"
		}
		return "Last backup: " + l.Finished.Local().Format("Jan 2 15:04") + ", failed"
	}
	return "Idle. No backup yet"
}

func (t *trayApp) update() {
	t.mu.Lock()
	r, err := t.status, t.err
	t.mu.Unlock()
	line := statusLine(r, err)
	t.setTip("DiskImager: " + line)
	t.setIcon(statusIcon(r, err))
	if err != nil || r == nil {
		return
	}
	t.announceUSB(r.USB)
	t.announceTravel(r.TravelJob)
	travelWelcome(r.Travel)
	// After an upgrade (or a rollback), hand over to the installed
	// version's tray. The installed exe always matches the running service.
	// A tray started by such a hand-over never hands over again, so a
	// mismatch that persists (e.g. an old service still running) cannot
	// make trays restart each other in a loop.
	if r.Version != appVersion && !trayHandedOver {
		windows.CloseHandle(trayMutex)
		trayMutex = 0
		t.nid.uFlags = 0
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&t.nid)))
		windows.ShellExecute(0, u16("open"), u16(installedExe()), u16("tray handover"), nil, windows.SW_SHOWNORMAL)
		procDestroyWindow.Call(t.hwnd)
		return
	}
	st := r.Status
	imaging := st.State == uploadapi.DeviceImaging
	var finished time.Time
	if st.Last != nil {
		finished = st.Last.Finished
	}
	if t.seen {
		if imaging && !t.wasImaging {
			msg := "Started from this PC."
			switch st.Origin {
			case uploadapi.OriginWeb:
				msg = "Started from offline.management."
			case uploadapi.OriginInitial:
				msg = "This PC is being backed up for the first time."
			}
			t.balloon("Backup started", msg+" You can keep working.", false)
		}
		if !finished.IsZero() && !finished.Equal(t.lastFinished) {
			if st.Last.OK {
				t.balloon("Backup finished", "The backup of this PC was uploaded and verified ("+humanBytes(st.Last.Size)+").", false)
			} else if st.Last.Message != "cancelled" {
				t.balloon("Backup failed", st.Last.Message, true)
			}
		}
	}
	t.seen, t.wasImaging, t.lastFinished = true, imaging, finished
	t.welcome(r)
	t.announceDrivers(r)
}

func suggestionKey(s uploadapi.DriverSuggestion) string { return s.InstanceID + "|" + s.PackageID }

// announceDrivers tells the user, once per tray session, about approved
// drivers for devices that have none.
func (t *trayApp) announceDrivers(r *pipeResponse) {
	if t.offered == nil {
		t.offered = map[string]bool{}
	}
	var fresh []uploadapi.DriverSuggestion
	for _, s := range r.Suggestions {
		if !s.Pending && !t.offered[suggestionKey(s)] {
			fresh = append(fresh, s)
		}
		t.offered[suggestionKey(s)] = true
	}
	switch {
	case len(fresh) == 1:
		t.balloon("Driver available for "+fresh[0].DeviceName,
			"Your organization approved "+fresh[0].PackageName+" for this device, which has no driver. Click here to install it.", false)
	case len(fresh) > 1:
		t.balloon(fmt.Sprintf("Drivers available for %d devices", len(fresh)),
			"Your organization approved drivers for devices on this PC that have none. Click here, or right-click the DiskImager icon, to install them.", false)
	}
}

// offerDriver asks whether to install suggestion i (or the first one not
// yet requested, for i < 0) and requests it.
func (t *trayApp) offerDriver(i int) {
	t.mu.Lock()
	r := t.status
	t.mu.Unlock()
	if r == nil {
		return
	}
	var s *uploadapi.DriverSuggestion
	for j := range r.Suggestions {
		if (i < 0 && !r.Suggestions[j].Pending) || j == i {
			s = &r.Suggestions[j]
			break
		}
	}
	if s == nil || s.Pending || !t.asking.CompareAndSwap(false, true) {
		return
	}
	sug := *s
	go func() {
		defer t.asking.Store(false)
		what := sug.PackageName
		if sug.Version != "" {
			what += " " + sug.Version
		}
		if sug.Provider != "" {
			what += " (" + sug.Provider + ")"
		}
		if messageBox(0, sug.DeviceName+" has no driver.\n\nYour organization approved this driver for it:\n"+what+
			"\n\nInstall it now? The device may restart briefly.", appTitle, mbYesNo|mbIconQuestion) != idYes {
			return
		}
		resp, err := askServiceReq(pipeRequest{Op: "install-driver", InstanceID: sug.InstanceID, PackageID: sug.PackageID}, 40*time.Second)
		if err == nil && resp.Error != "" {
			err = fmt.Errorf("%s", resp.Error)
		}
		if err != nil {
			messageBox(0, "The driver could not be requested:\n\n"+err.Error(), appTitle, mbIconWarning)
		} else {
			t.mu.Lock()
			t.notice = [2]string{"Installing driver", sug.PackageName + " will be installed for " + sug.DeviceName + " in a moment."}
			t.mu.Unlock()
			procPostMessageW.Call(t.hwnd, wmTrayNotice, 0, 0)
		}
		t.refresh()
	}()
}

// welcome opens the PC's status page once per user while the PC is
// unclaimed, so whoever installed it can claim it.
func (t *trayApp) welcome(r *pipeResponse) {
	if !r.Registered || r.Owner != "" || r.StatusURL == "" {
		return
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, settingsKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	if v, _, _ := k.GetStringValue("WelcomedDevice"); v == r.DeviceID {
		return
	}
	k.SetStringValue("WelcomedDevice", r.DeviceID)
	openPortal(r.StatusURL)
	t.balloon("This PC's machine code is "+r.CodeDisplay,
		"Give this code to whoever looks after your PCs. Click this icon any time to see this PC's page and the code.", false)
}

// openPortal opens a page of the portal; other addresses are refused.
func openPortal(url string) {
	if cloudURL == "" || !strings.HasPrefix(url, cloudURL+"/") {
		return
	}
	windows.ShellExecute(0, u16("open"), u16(url), nil, nil, windows.SW_SHOWNORMAL)
}

// openTravelPage shows the PC's travel page, with the steps and where the
// procedure is, over the whole screen: nobody looks at a tray icon.
// Microsoft Edge does that by itself (a window of its own, closed with
// Alt+F4); without Edge the page opens in the usual browser.
func openTravelPage(statusURL string) {
	u := strings.Replace(statusURL, "/device?", "/device/travel?", 1)
	if cloudURL == "" || !strings.HasPrefix(u, cloudURL+"/device/travel?") {
		return
	}
	for _, dir := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles")} {
		edge := filepath.Join(dir, "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(edge); dir == "" || err != nil {
			continue
		}
		// A profile of its own: with Edge open already, --kiosk would only add a tab there.
		profile := filepath.Join(os.TempDir(), "offline.management-travel")
		if exec.Command(edge, "--kiosk", u, "--edge-kiosk-type=fullscreen", "--no-first-run", "--user-data-dir="+profile).Start() == nil {
			return
		}
	}
	openPortal(u)
}

func (t *trayApp) menu() {
	t.mu.Lock()
	r, err := t.status, t.err
	t.mu.Unlock()
	m, _, _ := procCreatePopupMenu.Call()
	add := func(flags uintptr, id uintptr, text string) {
		procAppendMenuW.Call(m, flags, id, uintptr(unsafe.Pointer(u16(text))))
	}
	add(mfString|mfGrayed, 0, "offline.management DiskImager "+appVersion)
	canBackup := false
	if err == nil && r != nil && r.Registered {
		// Readable (not greyed) and copyable: the code is what the person
		// at the PC reads or sends to a technician.
		add(mfString, menuCopy, "Machine code:  "+r.CodeDisplay+"   (click to copy)")
		if r.Owner != "" {
			add(mfString|mfGrayed, 0, "Account: "+r.Owner)
		} else {
			add(mfString|mfGrayed, 0, "Account: not claimed yet")
		}
		canBackup = r.Status.State != uploadapi.DeviceImaging
	}
	add(mfString|mfGrayed, 0, statusLine(r, err))
	procAppendMenuW.Call(m, mfSeparator, 0, 0)
	if err == nil && r != nil && r.StatusURL != "" {
		// This PC's page needs no sign-in: the main way in for the person
		// at the PC, and a technician signed in gets its actions there.
		add(mfString, menuOpen, "Open this PC's page")
		procSetMenuDefaultItem.Call(m, menuOpen, 0) // shown in bold
	}
	if cloudURL != "" {
		add(mfString, menuSite, "Open the offline.management website (sign in)")
		if r == nil || r.StatusURL == "" {
			procSetMenuDefaultItem.Call(m, menuSite, 0)
		}
	}
	if r != nil && r.Travel != nil && r.Travel.State == uploadapi.TravelAway {
		// The trip's Windows is thrown away; what counts is at home.
		add(mfString|mfGrayed, menuBackup, "Back up now (not during a trip)")
	} else if canBackup {
		add(mfString, menuBackup, "Back up now")
	} else {
		add(mfString|mfGrayed, menuBackup, "Back up now")
	}
	add(mfString, menuUSB, "Make a restore USB stick…")
	// Travel mode: always listed, usable once a technician has switched
	// it on for this PC on the website.
	var travel *uploadapi.Travel
	if err == nil && r != nil {
		travel = r.Travel
	}
	switch {
	case travel == nil:
		add(mfString|mfGrayed, menuTravel, "Travel mode (not switched on for this PC)")
	case r.TravelJob != nil && r.TravelJob.Running:
		add(mfString|mfGrayed, menuTravel, "Travel mode: "+r.TravelJob.Step+"…")
	case travel.State == uploadapi.TravelAway:
		add(mfString, menuTravel, "Travel mode: bring my Windows back…")
	default:
		add(mfString, menuTravel, "Travel mode: prepare this laptop for travel…")
	}
	if err == nil && r != nil && len(r.Suggestions) > 0 {
		procAppendMenuW.Call(m, mfSeparator, 0, 0)
		for i, s := range r.Suggestions {
			if s.Pending {
				add(mfString|mfGrayed, 0, "Installing driver for "+s.DeviceName+"…")
			} else {
				add(mfString, uintptr(menuDriver+i), "Install driver for "+s.DeviceName+"…")
			}
		}
	}
	procAppendMenuW.Call(m, mfSeparator, 0, 0)
	add(mfString, menuHide, "Hide this icon until next sign-in")

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(t.hwnd)
	cmd, _, _ := procTrackPopupMenu.Call(m, tpmRetCmd|tpmRightBtn, uintptr(pt.x), uintptr(pt.y), 0, t.hwnd, 0)
	procPostMessageW.Call(t.hwnd, wmNull, 0, 0)
	procDestroyMenu.Call(m)

	switch cmd {
	case menuBackup:
		go func() {
			resp, err := askService("backup")
			if err == nil && resp.Error != "" {
				err = fmt.Errorf("%s", resp.Error)
			}
			if err != nil {
				messageBox(0, "The backup could not be started:\n\n"+err.Error(), appTitle, mbIconWarning)
			}
			t.refresh()
		}()
	case menuCopy:
		if r != nil {
			if err := copyText(t.hwnd, r.CodeDisplay); err != nil {
				t.balloon("Could not copy the machine code", "Read it from the menu instead: "+r.CodeDisplay, true)
			} else {
				t.balloon("Machine code "+r.CodeDisplay+" copied", "Paste it in a message to your technician, or read it to them.", false)
			}
		}
	case menuTravel:
		if travel == nil {
			break
		}
		go func() {
			// In front and with the keyboard (a box without an owner opens
			// behind otherwise); No is the default: Enter wipes nothing.
			closeTravelWelcome() // or the question opens behind it
			if messageBox(0, travelConfirm(travel), appTitle+" travel mode", mbYesNo|mbIconWarning|0x100|0x10000|0x40000) != idYes {
				return
			}
			// Programs first: what is unsaved in them would be missing from
			// the backup. On the way back too: the trip's Windows is replaced.
			if !closeForTravel() {
				return
			}
			resp, err := askService("travel")
			if err == nil && resp.Error != "" {
				err = fmt.Errorf("%s", resp.Error)
			}
			if err != nil {
				messageBox(0, "Travel mode could not start:\n\n"+err.Error(), appTitle, mbIconWarning)
				return
			}
			openTravelPage(r.StatusURL)
			t.refresh()
		}()
	case menuSite:
		openPortal(cloudURL + "/")
	case menuOpen:
		openPortal(r.StatusURL)
	case menuUSB:
		if exe, err := os.Executable(); err == nil {
			if err := exec.Command(exe, "usb").Start(); err != nil {
				messageBox(0, "Could not open the USB stick window:\n\n"+err.Error(), appTitle, mbIconWarning)
			}
		}
	case menuHide:
		procDestroyWindow.Call(t.hwnd)
	default:
		if cmd >= menuDriver && r != nil && int(cmd-menuDriver) < len(r.Suggestions) {
			t.offerDriver(int(cmd - menuDriver))
		}
	}
}

// openOwnPage opens this PC's page; false when the PC has none yet.
func (t *trayApp) openOwnPage() bool {
	t.mu.Lock()
	r, err := t.status, t.err
	t.mu.Unlock()
	if err != nil || r == nil || r.StatusURL == "" {
		return false
	}
	openPortal(r.StatusURL)
	return true
}

// announceUSB tells the person at the PC about a restore USB stick being
// written (perhaps by a technician from the website) and when it is ready.
func (t *trayApp) announceUSB(u *usbJobState) {
	if u == nil || time.Since(u.At) > 10*time.Minute && !(u.State == "downloading" || u.State == "writing" || u.State == "verifying") {
		return
	}
	phase := u.State
	if phase == "downloading" || phase == "verifying" {
		phase = "writing"
	}
	key := phase + u.At.Format(time.RFC3339Nano)
	if phase == "writing" {
		key = phase // one notice per write, not per progress step
	}
	if key == t.usbSeen {
		return
	}
	first := t.usbSeen == "" && phase != "writing" // a result from before this tray started
	t.usbSeen = key
	if first {
		return
	}
	switch phase {
	case "writing":
		t.balloon("Making a restore USB stick", "The restore system is being put on the USB stick"+
			map[bool]string{true: " " + u.Disk, false: ""}[u.Disk != ""]+". Leave it plugged in until this PC says it is ready.", false)
	case "done":
		t.balloon("The restore USB stick is ready", "You can take it out now. Keep it with the PC.", false)
	default:
		t.balloon("The USB stick was not written", u.Error, true)
	}
}

// announceTravel says each step of the travel procedure once.
func (t *trayApp) announceTravel(j *travelJobState) {
	if j == nil {
		return
	}
	said := j.Step + "|" + j.Error
	if j.Restart {
		said += "|restart"
	}
	if said == t.travelSaid {
		return
	}
	t.travelSaid = said
	switch {
	case j.Error != "":
		t.balloon("Travel mode stopped", j.Error, true)
	case j.Restart:
		t.balloon("Travel mode: restarting", "This laptop restarts in a few seconds. Leave it on and plugged in.", false)
	case j.Running:
		t.balloon("Travel mode", j.Step+". Please do not use the laptop meanwhile.", false)
	}
}

var travelWelcomed sync.Once

// travelWelcome tells the person, once, on the trip's Windows, what this
// laptop now is and how their own Windows comes back. The note that it
// was said is kept in their profile, which is new on every trip.
func travelWelcome(t *uploadapi.Travel) {
	if t == nil || t.State != uploadapi.TravelAway {
		return
	}
	travelWelcomed.Do(func() {
		dir, err := os.UserCacheDir()
		if err != nil {
			return
		}
		mark := filepath.Join(dir, "offline.management-travel-welcome")
		if _, err := os.Stat(mark); err == nil {
			return
		}
		os.WriteFile(mark, nil, 0o600)
		go func() {
			// Windows opens the Start menu by itself at a new account's
			// first sign-in, over everything: wait until it is closed.
			for i := 0; i < 600 && shellSurfaceInFront(); i++ {
				time.Sleep(time.Second)
			}
			messageBox(0, travelWelcomeTitle+"\n\n"+
				"Nothing of yours is on it: your own Windows and files are in your organization's backup, not here. What you save on this laptop during the trip is NOT backed up.\n\n"+
				"After your trip: click the DiskImager icon next to the clock, choose \"Travel mode: bring my Windows back\", and call your technician. Only they can approve it.",
				appTitle+" travel mode", 0x40 /* information */ |0x10000|0x40000)
		}()
	})
}

const travelWelcomeTitle = "This laptop is ready for your trip."

var (
	procGetForegroundWindow = user32.NewProc("GetForegroundWindow")
	procFindWindowW         = user32.NewProc("FindWindowW")
)

// shellSurfaceInFront reports whether the Start menu, Search or another
// of Windows' own full surfaces has the foreground.
func shellSurfaceInFront() bool {
	h, _, _ := procGetForegroundWindow.Call()
	if h == 0 {
		return false
	}
	cls := make([]uint16, 64)
	procGetClassNameW.Call(h, uintptr(unsafe.Pointer(&cls[0])), uintptr(len(cls)))
	return windows.UTF16ToString(cls) == "Windows.UI.Core.CoreWindow"
}

// closeTravelWelcome closes the trip's notice if it is still open (it and
// travel mode's question have the same title; only the notice can be open
// when this is called).
func closeTravelWelcome() {
	if h, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(u16("#32770"))), uintptr(unsafe.Pointer(u16(appTitle+" travel mode")))); h != 0 {
		procPostMessageW.Call(h, 0x0010 /* WM_CLOSE */, 0, 0)
		time.Sleep(300 * time.Millisecond)
	}
}
