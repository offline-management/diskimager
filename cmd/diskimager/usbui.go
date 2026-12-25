//go:build windows

package main

import (
	"fmt"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"offline.management/diskimager/internal/usbstick"
)

// DiskImager.exe usb: a window for the person at the PC (or a technician
// sitting there) to put the restore system on a USB stick. It runs as the
// signed-in user; the service does the writing (pipe: usb-list,
// usb-write), so no administrator rights are needed.

const (
	idUSBList    = 201
	idUSBWrite   = 202
	idUSBRefresh = 203

	lbsNotify      = 0x0001
	lbsNoIntegral  = 0x0100
	wsVScroll      = 0x00200000
	wsBorder       = 0x00800000
	lbAddString    = 0x0180
	lbResetContent = 0x0184
	lbSetCurSel    = 0x0186
	lbGetCurSel    = 0x0188
	lbnSelChange   = 1
)

type usbApp struct {
	hwnd, list, write, refresh, progress, status uintptr

	mu       sync.Mutex
	disks    []usbstick.Disk // as last listed by the service
	job      *usbJobState
	err      error
	asking   bool
	lastList time.Time

	shown      []string        // the list box's lines
	shownDisks []usbstick.Disk // and their disks
	running    bool
	closing    bool
}

var usbw usbApp

func runUSBUI() {
	runtime.LockOSThread()
	icc := initCommonControlsEx{size: 8, icc: iccProgress | iccStandard}
	procInitCommonControlsE.Call(uintptr(unsafe.Pointer(&icc)))
	hInst, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	icon, _, _ := procLoadIconW.Call(hInst, 1)
	if icon == 0 {
		icon, _, _ = procLoadIconW.Call(0, idiApp)
	}
	className := u16("DiskImagerUSB")
	wc := wndClassEx{lpfnWndProc: windows.NewCallback(usbWndProc), hInstance: hInst, hIcon: icon, hIconSm: icon,
		hCursor: cursor, hbrBackground: colorBtnFace + 1, lpszClassName: className}
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	dpi := 96
	if procGetDpiForSystem.Find() == nil {
		if d, _, _ := procGetDpiForSystem.Call(); d != 0 {
			dpi = int(d)
		}
	}
	s := func(v int) uintptr { return uintptr(v * dpi / 96) }
	const style = wsOverlapped | wsCaption | wsSysMenu | wsMinimizeBox
	rc := winRect{0, 0, int32(s(520)), int32(s(300))}
	procAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&rc)), style, 0, 0)
	w, h := uintptr(rc.right-rc.left), uintptr(rc.bottom-rc.top)
	sw, _, _ := procGetSystemMetrics.Call(smCxScreen)
	sh, _, _ := procGetSystemMetrics.Call(smCyScreen)
	usbw.hwnd, _, _ = procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(u16("Make a restore USB stick"))), style, (sw-w)/2, (sh-h)/2, w, h, 0, 0, hInst, 0)
	if usbw.hwnd == 0 {
		messageBox(0, "Could not create the window.", appTitle, mbIconError)
		return
	}
	child := func(exStyle uintptr, class, text string, style uintptr, x, y, cx, cy int, id uintptr) uintptr {
		hw, _, _ := procCreateWindowExW.Call(exStyle, uintptr(unsafe.Pointer(u16(class))), uintptr(unsafe.Pointer(u16(text))),
			wsChild|wsVisible|style, s(x), s(y), s(cx), s(cy), usbw.hwnd, id, hInst, 0)
		return hw
	}
	introText := "Plug in a USB stick (1 GB or larger), choose it below and click Write. " +
		"Everything on the stick is erased. The stick then starts the restore system on any PC."
	if runtime.GOARCH == "arm64" {
		introText = "Plug in a USB stick (4 GB or larger), choose it and click Write. Everything on it is erased. " +
			"The stick is made from this PC's own recovery image, for PCs of this model."
	}
	intro := child(0, "STATIC", introText, ssNoPrefix, 14, 12, 492, 40, 0)
	usbw.list = child(wsExClient, "LISTBOX", "", wsTabStop|wsVScroll|lbsNotify|lbsNoIntegral, 14, 58, 492, 110, idUSBList)
	usbw.refresh = child(0, "BUTTON", "Look again", wsTabStop|bsPushButton, 14, 176, 110, 28, idUSBRefresh)
	usbw.write = child(0, "BUTTON", "Write", wsTabStop|bsDefPushButton, 382, 176, 124, 28, idUSBWrite)
	usbw.progress = child(0, "msctls_progress32", "", pbsSmooth, 14, 216, 492, 18, 0)
	usbw.status = child(0, "STATIC", "", ssNoPrefix, 14, 242, 492, 50, 0)
	font, _, _ := procCreateFontW.Call(uintptr(-(9*dpi+36)/72), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0,
		uintptr(unsafe.Pointer(u16("Segoe UI"))))
	for _, c := range []uintptr{intro, usbw.list, usbw.refresh, usbw.write, usbw.status} {
		sendMessage(c, wmSetFont, font, 1)
	}
	sendMessage(usbw.progress, pbmSetRange, 0, 1000)
	enable(usbw.write, false)
	setText(usbw.status, "Looking for USB sticks…")
	usbw.ask("usb-list")

	procShowWindow.Call(usbw.hwnd, swShow)
	procUpdateWindow.Call(usbw.hwnd)
	procSetTimer.Call(usbw.hwnd, timerID, 300, 0)
	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		if d, _, _ := procIsDialogMessageW.Call(usbw.hwnd, uintptr(unsafe.Pointer(&m))); d != 0 {
			continue
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

// ask sends a request to the service without blocking the window.
func (a *usbApp) ask(op string) {
	a.mu.Lock()
	if a.asking {
		a.mu.Unlock()
		return
	}
	a.asking = true
	a.mu.Unlock()
	go func() {
		r, err := askServiceReq(pipeRequest{Op: op}, 20*time.Second)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.asking, a.err = false, err
		if err == nil {
			a.job = r.USB
			if op == "usb-list" {
				a.disks, a.lastList = r.USBDisks, time.Now()
			}
		}
	}()
}

func (a *usbApp) selected() *usbstick.Disk {
	i := int(int32(sendMessage(a.list, lbGetCurSel, 0, 0)))
	if i < 0 || i >= len(a.shownDisks) {
		return nil
	}
	d := a.shownDisks[i]
	return &d
}

func (a *usbApp) tick() {
	a.mu.Lock()
	disks, job, err, last := a.disks, a.job, a.err, a.lastList
	a.mu.Unlock()
	if job != nil && (job.State == "done" || job.State == "failed" || job.State == "cancelled") && time.Since(job.At) > 10*time.Minute {
		job = nil // an earlier stick's
	}
	a.running = job != nil && (job.State == "downloading" || job.State == "writing" || job.State == "verifying")
	if a.running {
		a.ask("usb-status")
	} else if time.Since(last) > 3*time.Second {
		a.ask("usb-list") // notices a stick plugged in or taken out
	}
	if a.closing && !a.running {
		procDestroyWindow.Call(a.hwnd)
		return
	}

	// The list, rebuilt only when it changed, keeping the selection.
	var lines []string
	for _, d := range disks {
		l := usbstick.Describe(d)
		if d.Refused != "" {
			l += "  — cannot be used: " + d.Refused
		}
		lines = append(lines, l)
	}
	if fmt.Sprint(lines) != fmt.Sprint(a.shown) {
		sel := a.selected()
		sendMessage(a.list, lbResetContent, 0, 0)
		pick := -1
		for i, l := range lines {
			sendMessage(a.list, lbAddString, 0, uintptr(unsafe.Pointer(u16(l))))
			if sel != nil && disks[i].ID == sel.ID {
				pick = i
			}
		}
		if pick < 0 { // one usable stick: chosen for them
			n := 0
			for i, d := range disks {
				if d.Refused == "" {
					pick, n = i, n+1
				}
			}
			if n != 1 {
				pick = -1
			}
		}
		sendMessage(a.list, lbSetCurSel, uintptr(pick), 0)
		a.shown, a.shownDisks = lines, disks
	}
	sel := a.selected()
	enable(a.write, true)
	enable(a.refresh, !a.running)
	enable(a.list, !a.running)
	switch {
	case a.running:
		setText(a.write, "Stop")
	default:
		setText(a.write, "Write")
		enable(a.write, sel != nil && sel.Refused == "")
	}

	var msg string
	pos := 0
	switch {
	case err != nil:
		msg = "The DiskImager service does not answer: " + err.Error()
	case job != nil && job.State == "downloading":
		msg = fmt.Sprintf("Downloading the restore system… %s", usbstick.Human(job.Done))
	case job != nil && (job.State == "writing" || job.State == "verifying"):
		if job.Total > 0 {
			pos = int(job.Done * 1000 / job.Total)
		}
		verb := "Writing"
		if job.State == "verifying" {
			verb = "Checking"
		}
		msg = fmt.Sprintf("%s %s… %d%%. Do not take the stick out.", verb, job.Disk, pos/10)
	case job != nil && job.State == "done":
		pos = 1000
		msg = "Done: the stick is ready. Take it out and keep it with the PC. To use it, plug it in, " +
			"turn the PC on while pressing its boot-menu key, and choose the USB stick."
	case job != nil && job.Error != "":
		msg = "The stick was not written: " + job.Error
	case len(disks) == 0:
		msg = "No USB stick found. Plug one in; it shows up here by itself."
	case sel == nil:
		msg = "Choose the USB stick to write."
	case sel.Refused != "":
		msg = "This disk cannot be used: " + sel.Refused + "."
	default:
		msg = "Ready to write " + usbstick.Describe(*sel) + "."
	}
	setText(a.status, msg)
	sendMessage(a.progress, pbmSetPos, uintptr(pos), 0)
}

func (a *usbApp) writeOrStop() {
	if a.running {
		if messageBox(a.hwnd, "Stop writing? The stick will not be usable until it is written again.", appTitle, mbYesNo|mbIconWarning) == idYes {
			go askServiceReq(pipeRequest{Op: "usb-cancel"}, 10*time.Second)
		}
		return
	}
	d := a.selected()
	if d == nil || d.Refused != "" {
		return
	}
	if messageBox(a.hwnd, "Erase everything on this disk and put the restore system on it?\n\n"+usbstick.Describe(*d)+
		"\n\nFiles on it now are lost.", appTitle, mbYesNo|mbIconWarning) != idYes {
		return
	}
	go func() {
		r, err := askServiceReq(pipeRequest{Op: "usb-write", Disk: d.ID}, 20*time.Second)
		if err == nil && r.Error != "" {
			err = fmt.Errorf("%s", r.Error)
		}
		a.mu.Lock()
		if err == nil {
			a.job = r.USB
		}
		a.mu.Unlock()
		if err != nil {
			messageBox(a.hwnd, "The stick could not be written:\n\n"+err.Error(), appTitle, mbIconWarning)
		}
	}()
}

func usbWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmCommand:
		code, id := (wParam>>16)&0xFFFF, wParam&0xFFFF
		switch {
		case id == idUSBWrite && code == bnClicked:
			usbw.writeOrStop()
		case id == idUSBRefresh && code == bnClicked:
			usbw.ask("usb-list")
		case id == idUSBList && code == lbnSelChange:
			usbw.tick()
		}
		return 0
	case wmTimer:
		usbw.tick()
		return 0
	case wmClose:
		if usbw.running {
			if messageBox(hwnd, "The stick is being written. Stop and close?", appTitle, mbYesNo|mbIconWarning) == idYes {
				go askServiceReq(pipeRequest{Op: "usb-cancel"}, 10*time.Second)
				usbw.closing = true
			}
			return 0
		}
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}
