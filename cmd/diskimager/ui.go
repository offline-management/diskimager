//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	idEdit   = 101
	idBrowse = 102
	idStart  = 103
	timerID  = 1
)

type imageJob struct {
	cancel    context.CancelFunc
	prog      *progressState
	done      chan struct{}
	res       *imageResult
	err       error
	log       *logger
	logPath   string
	canceling bool
}

type app struct {
	hwnd, edit, browse, start, progress, status uintptr
	code, codeInfo                              uintptr
	scale                                       func(int) uintptr
	codeShown                                   bool
	shownCode, shownInfo                        string
	disk                                        *diskInfo
	ready                                       bool
	job                                         *imageJob
	closing                                     bool
	marquee                                     bool
	lastStatus                                  string
}

var ui app

func runUI() {
	runtime.LockOSThread()

	icc := initCommonControlsEx{size: 8, icc: iccProgress | iccStandard}
	procInitCommonControlsE.Call(uintptr(unsafe.Pointer(&icc)))

	hInst, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	icon, _, _ := procLoadIconW.Call(hInst, 1) // icon resource from go-winres, if any
	if icon == 0 {
		icon, _, _ = procLoadIconW.Call(0, idiApp)
	}
	className := u16("DiskImagerMain")
	wc := wndClassEx{
		lpfnWndProc:   windows.NewCallback(wndProc),
		hInstance:     hInst,
		hIcon:         icon,
		hIconSm:       icon,
		hCursor:       cursor,
		hbrBackground: colorBtnFace + 1,
		lpszClassName: className,
	}
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	dpi := 96
	if procGetDpiForSystem.Find() == nil {
		if d, _, _ := procGetDpiForSystem.Call(); d != 0 {
			dpi = int(d)
		}
	}
	s := func(v int) uintptr { return uintptr(v * dpi / 96) }
	ui.scale = s

	const style = wsOverlapped | wsCaption | wsSysMenu | wsMinimizeBox
	rc := winRect{0, 0, int32(s(520)), int32(s(156))}
	procAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&rc)), style, 0, 0)
	w, h := uintptr(rc.right-rc.left), uintptr(rc.bottom-rc.top)
	sw, _, _ := procGetSystemMetrics.Call(smCxScreen)
	sh, _, _ := procGetSystemMetrics.Call(smCyScreen)
	ui.hwnd, _, _ = procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(u16(appTitle))), style,
		(sw-w)/2, (sh-h)/2, w, h, 0, 0, hInst, 0)
	if ui.hwnd == 0 {
		messageBox(0, "Could not create the main window.", appTitle, mbIconError)
		return
	}

	child := func(exStyle uintptr, class, text string, style uintptr, x, y, cx, cy int, id uintptr) uintptr {
		hw, _, _ := procCreateWindowExW.Call(exStyle, uintptr(unsafe.Pointer(u16(class))), uintptr(unsafe.Pointer(u16(text))),
			wsChild|wsVisible|style, s(x), s(y), s(cx), s(cy), ui.hwnd, id, hInst, 0)
		return hw
	}
	ui.edit = child(wsExClient, "EDIT", "", wsTabStop|esAutoHScroll, 14, 14, 390, 25, idEdit)
	ui.browse = child(0, "BUTTON", "Browse…", wsTabStop|bsPushButton, 412, 13, 94, 27, idBrowse)
	ui.progress = child(0, "msctls_progress32", "", pbsSmooth, 14, 52, 492, 18, 0)
	ui.status = child(0, "STATIC", "", ssNoPrefix, 14, 80, 492, 34, 0)
	ui.start = child(0, "BUTTON", "Create image", wsTabStop|bsDefPushButton, 382, 117, 124, 28, idStart)
	ui.code = child(0, "STATIC", "", ssNoPrefix|ssCenter, 14, 46, 492, 44, 0)
	ui.codeInfo = child(0, "STATIC", "", ssNoPrefix|ssCenter, 14, 92, 492, 36, 0)
	procShowWindow.Call(ui.code, swHide)
	procShowWindow.Call(ui.codeInfo, swHide)
	bigFont, _, _ := procCreateFontW.Call(uintptr(-(26*dpi+36)/72), 0, 0, 0, 700, 0, 0, 0, 1, 0, 0, 5, 0,
		uintptr(unsafe.Pointer(u16("Consolas"))))
	sendMessage(ui.code, wmSetFont, bigFont, 1)

	font, _, _ := procCreateFontW.Call(uintptr(-(9*dpi+36)/72), 0, 0, 0, 400, 0, 0, 0, 1, 0, 0, 5, 0,
		uintptr(unsafe.Pointer(u16("Segoe UI"))))
	for _, c := range []uintptr{ui.edit, ui.browse, ui.status, ui.start, ui.codeInfo} {
		sendMessage(c, wmSetFont, font, 1)
	}
	cueText := "Choose a file, or paste an upload URL from dimgserver"
	if cloudURL != "" {
		cueText = "Leave empty to upload to offline.management, or choose a file"
	}
	cue := u16z(cueText)
	sendMessage(ui.edit, emSetCue, 1, uintptr(unsafe.Pointer(&cue[0])))
	sendMessage(ui.progress, pbmSetRange, 0, 1000)

	setText(ui.edit, loadLastDestination())
	ui.detect()

	procShowWindow.Call(ui.hwnd, swShow)
	procUpdateWindow.Call(ui.hwnd)
	procSetTimer.Call(ui.hwnd, timerID, 200, 0)

	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		if d, _, _ := procIsDialogMessageW.Call(ui.hwnd, uintptr(unsafe.Pointer(&m))); d != 0 {
			continue
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func wndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmCommand:
		if (wParam>>16)&0xFFFF == bnClicked {
			switch wParam & 0xFFFF {
			case idBrowse:
				ui.chooseTarget()
			case idStart:
				ui.startOrCancel()
			}
		}
		return 0
	case wmTimer:
		ui.tick()
		return 0
	case wmClose:
		if ui.job != nil {
			if messageBox(hwnd, "An image is being created. Stop and discard it?", appTitle, mbYesNo|mbIconWarning) == idYes {
				ui.closing = true
				ui.cancelJob()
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

func (a *app) setStatus(s string) {
	if s != a.lastStatus {
		a.lastStatus = s
		setText(a.status, s)
	}
}

func (a *app) setMarquee(on bool) {
	if on == a.marquee {
		return
	}
	a.marquee = on
	st, _, _ := procGetWindowLongPtrW.Call(a.progress, gwlStyle)
	if on {
		procSetWindowLongPtrW.Call(a.progress, gwlStyle, st|pbsMarquee)
		sendMessage(a.progress, pbmSetMarq, 1, 30)
	} else {
		sendMessage(a.progress, pbmSetMarq, 0, 0)
		procSetWindowLongPtrW.Call(a.progress, gwlStyle, st&^pbsMarquee)
		sendMessage(a.progress, pbmSetRange, 0, 1000)
	}
}

func (a *app) detect() {
	v := windows.RtlGetVersion()
	if v.MajorVersion < 10 || v.BuildNumber < minBuild {
		a.setStatus(fmt.Sprintf("This tool requires Windows 11 24H2 (build %d) or later. This PC runs build %d.", minBuild, v.BuildNumber))
		enable(a.start, false)
		enable(a.browse, false)
		return
	}
	_, disk, err := systemDisk()
	if err == nil {
		err = disk.checkSupported()
	}
	if err != nil {
		a.setStatus("Cannot image this PC: " + err.Error())
		enable(a.start, false)
		enable(a.browse, false)
		return
	}
	a.disk, a.ready = disk, true
	a.setStatus("Source: " + disk.summary())
}

func (a *app) chooseTarget() {
	buf := make([]uint16, 32768)
	def := defaultImageName()
	initial := ""
	if exe, err := os.Executable(); err == nil {
		initial = filepath.Dir(exe)
	}
	if cur := strings.TrimSpace(getText(a.edit)); cur != "" && filepath.IsAbs(cur) {
		def, initial = filepath.Base(cur), filepath.Dir(cur)
	}
	copy(buf, u16z(def))
	filter := u16z("Disk image (*.dimg)\x00*.dimg\x00All files (*.*)\x00*.*\x00")
	ofn := openFileName{
		owner:       a.hwnd,
		filter:      &filter[0],
		filterIndex: 1,
		file:        &buf[0],
		maxFile:     uint32(len(buf)),
		initialDir:  u16(initial),
		title:       u16("Save disk image as"),
		flags:       ofnOverwrite | ofnHideRO | ofnNoChDir | ofnPathMust | ofnNoROReturn | ofnExplorer,
		defExt:      u16("dimg"),
	}
	ofn.structSize = uint32(unsafe.Sizeof(ofn))
	if r, _, _ := procGetSaveFileNameW.Call(uintptr(unsafe.Pointer(&ofn))); r == 0 {
		return
	}
	path := windows.UTF16ToString(buf)
	if err := checkTarget(path, a.disk); err != nil {
		messageBox(a.hwnd, err.Error(), appTitle, mbIconWarning)
		return
	}
	setText(a.edit, path)
}

func logPathFor(target string) string {
	base := strings.TrimSuffix(target, filepath.Ext(target))
	if base+".log" == target {
		return target + ".log"
	}
	return base + ".log"
}

func (a *app) startOrCancel() {
	if a.job != nil {
		if !a.job.canceling {
			a.cancelJob()
		}
		return
	}
	if !a.ready {
		return
	}
	text := getText(a.edit)
	if strings.TrimSpace(text) == "" && cloudURL == "" {
		a.chooseTarget()
		if text = getText(a.edit); strings.TrimSpace(text) == "" {
			return
		}
	}
	dest, err := parseDestination(text)
	if err == nil && dest.isLocal() {
		err = checkTarget(dest.Local, a.disk)
	}
	if err != nil {
		messageBox(a.hwnd, err.Error(), appTitle, mbIconWarning)
		return
	}
	saveLastDestination(strings.TrimSpace(text))

	ctx, cancel := context.WithCancel(context.Background())
	j := &imageJob{cancel: cancel, prog: &progressState{}, done: make(chan struct{}), logPath: dest.logPath()}
	j.log = newLogger(j.logPath)
	a.job = j
	go func() {
		defer close(j.done)
		defer func() {
			if r := recover(); r != nil {
				j.err = fmt.Errorf("internal error: %v", r)
				j.log.Printf("PANIC: %v\r\n%s", r, debug.Stack())
			}
		}()
		j.res, j.err = runImage(ctx, dest, j.prog, j.log)
		if j.err != nil {
			j.log.Printf("FAILED: %v", j.err)
		}
		if dest.Cloud != nil {
			dest.finishCloud(j.err != nil)
		}
		if dest.Remote != nil || dest.slot != nil {
			j.prog.set("Sending log to the server", true)
			if err := dest.uploadLog(j.logPath); err != nil {
				j.log.Printf("could not send the log to the server: %v", err)
			}
		}
	}()

	keepAwake(true)
	enable(a.browse, false)
	enable(a.edit, false)
	setText(a.start, "Cancel")
	sendMessage(a.progress, pbmSetPos, 0, 0)
	a.layout(false)
	a.shownCode, a.shownInfo = "", ""
	a.setStatus("Preparing…")
}

func (a *app) cancelJob() {
	if a.job == nil {
		return
	}
	a.job.canceling = true
	a.job.cancel()
	enable(a.start, false)
	a.setStatus("Cancelling…")
}

// layout shows or hides the claim-code area, growing the window to fit.
func (a *app) layout(showCode bool) {
	if showCode == a.codeShown {
		return
	}
	a.codeShown = showCode
	s := a.scale
	extra := 0
	sw := uintptr(swHide)
	if showCode {
		extra, sw = 86, swShow
	}
	procShowWindow.Call(a.code, sw)
	procShowWindow.Call(a.codeInfo, sw)
	move := func(h uintptr, x, y, cx, cy int) { procMoveWindow.Call(h, s(x), s(y), s(cx), s(cy), 1) }
	move(a.progress, 14, 52+extra, 492, 18)
	move(a.status, 14, 80+extra, 492, 34)
	move(a.start, 382, 117+extra, 124, 28)
	rc := winRect{0, 0, int32(s(520)), int32(s(156 + extra))}
	procAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&rc)), wsOverlapped|wsCaption|wsSysMenu|wsMinimizeBox, 0, 0)
	var cur winRect
	procGetWindowRect.Call(a.hwnd, uintptr(unsafe.Pointer(&cur)))
	procMoveWindow.Call(a.hwnd, uintptr(cur.left), uintptr(cur.top), uintptr(rc.right-rc.left), uintptr(rc.bottom-rc.top), 1)
}

// showClaim updates the claim-code area from the job's state.
func (a *app) showClaim(p *progressState, final bool) {
	code, url, by, _ := p.claim()
	if code == "" {
		return
	}
	a.layout(true)
	info := "Enter this code at " + url + " to keep the image.\r\nUnclaimed images are limited to 50 GB and deleted after 72 hours."
	if i := strings.Index(url, "/claim"); i > 0 {
		info = "Enter this code at " + url[:i] + "/claim to keep the image.\r\nUnclaimed images are limited to 50 GB and deleted after 72 hours."
	}
	if by != "" {
		info = "Claimed by " + by + ". The image will be in that account."
	} else if final {
		info = "Not claimed yet: enter the code at " + url + " within 72 hours,\r\nor the image is deleted."
	}
	if code != a.shownCode {
		a.shownCode = code
		setText(a.code, code)
	}
	if info != a.shownInfo {
		a.shownInfo = info
		setText(a.codeInfo, info)
	}
}

func (a *app) tick() {
	j := a.job
	if j == nil {
		return
	}
	select {
	case <-j.done:
		a.finish(j)
		return
	default:
	}
	if j.canceling {
		a.setMarquee(true)
		return
	}
	a.showClaim(j.prog, false)
	phase, busy, done, total, start := j.prog.snapshot()
	if j.prog.netWaiting() {
		a.setMarquee(true)
		a.setStatus("Waiting for the network… The backup continues when the connection returns.")
		return
	}
	if code, _, _, waiting := j.prog.claim(); waiting {
		a.setMarquee(true)
		a.setStatus("Paused at 50 GB: unclaimed images can't be larger. Claim code " + code + " to continue.")
		return
	}
	a.setMarquee(busy)
	if busy {
		a.setStatus(phase + "…")
		return
	}
	if total > 0 {
		sendMessage(a.progress, pbmSetPos, uintptr(done*1000/total), 0)
	}
	s := fmt.Sprintf("Imaging… %s of %s", humanBytes(done), humanBytes(total))
	if el := time.Since(start).Seconds(); el >= 3 && done > 0 {
		rate := float64(done) / el
		left := time.Duration(float64(total-done)/rate) * time.Second
		s += fmt.Sprintf(" · %.0f MB/s · about %s left", rate/1e6, roundETA(left))
	}
	a.setStatus(s)
}

func roundETA(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "1 min"
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()+0.5))
	default:
		return fmt.Sprintf("%dh %02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func (a *app) finish(j *imageJob) {
	a.job = nil
	if j.err == nil {
		a.showClaim(j.prog, true)
	} else {
		a.layout(false)
		a.shownCode, a.shownInfo = "", ""
	}
	keepAwake(false)
	j.log.Close()
	a.setMarquee(false)
	enable(a.start, true)
	enable(a.browse, true)
	enable(a.edit, true)
	setText(a.start, "Create image")

	switch {
	case j.err == nil:
		sendMessage(a.progress, pbmSetPos, 1000, 0)
		r := j.res
		msg := fmt.Sprintf("Image saved: %s (%s for %s of disk data) in %s.", r.Path, humanBytes(r.FileSize), humanBytes(r.Captured), r.Elapsed.Round(time.Second))
		if code, _, _, _ := j.prog.claim(); code != "" {
			msg = fmt.Sprintf("Image uploaded and verified: %s for %s of disk data in %s.", humanBytes(r.FileSize), humanBytes(r.Captured), r.Elapsed.Round(time.Second))
		}
		if r.Warnings > 0 {
			msg += fmt.Sprintf(" %d warning(s) — see %s.", r.Warnings, filepath.Base(j.logPath))
		}
		a.setStatus(msg)
		procMessageBeep.Call(mbIconInfo)
	case errors.Is(j.err, context.Canceled):
		sendMessage(a.progress, pbmSetPos, 0, 0)
		a.setStatus("Cancelled. No image was saved.")
	default:
		sendMessage(a.progress, pbmSetPos, 0, 0)
		a.setStatus("Failed: " + j.err.Error())
		if !a.closing {
			messageBox(a.hwnd, "The image could not be created:\n\n"+j.err.Error()+"\n\nDetails are in "+j.logPath, appTitle, mbIconError)
		}
	}
	if a.closing {
		procDestroyWindow.Call(a.hwnd)
	}
}
