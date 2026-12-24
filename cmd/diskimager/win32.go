//go:build windows

package main

import (
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	comctl32 = windows.NewLazySystemDLL("comctl32.dll")
	comdlg32 = windows.NewLazySystemDLL("comdlg32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procRegisterClassExW    = user32.NewProc("RegisterClassExW")
	procCreateWindowExW     = user32.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procIsDialogMessageW    = user32.NewProc("IsDialogMessageW")
	procPostQuitMessage     = user32.NewProc("PostQuitMessage")
	procSendMessageW        = user32.NewProc("SendMessageW")
	procSetWindowTextW      = user32.NewProc("SetWindowTextW")
	procGetWindowTextW      = user32.NewProc("GetWindowTextW")
	procGetWindowTextLenW   = user32.NewProc("GetWindowTextLengthW")
	procEnableWindow        = user32.NewProc("EnableWindow")
	procMessageBoxW         = user32.NewProc("MessageBoxW")
	procSetTimer            = user32.NewProc("SetTimer")
	procLoadCursorW         = user32.NewProc("LoadCursorW")
	procLoadIconW           = user32.NewProc("LoadIconW")
	procDestroyWindow       = user32.NewProc("DestroyWindow")
	procShowWindow          = user32.NewProc("ShowWindow")
	procUpdateWindow        = user32.NewProc("UpdateWindow")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procAdjustWindowRectEx  = user32.NewProc("AdjustWindowRectEx")
	procGetDpiForSystem     = user32.NewProc("GetDpiForSystem")
	procGetWindowLongPtrW   = user32.NewProc("GetWindowLongPtrW")
	procSetWindowLongPtrW   = user32.NewProc("SetWindowLongPtrW")
	procMessageBeep         = user32.NewProc("MessageBeep")
	procMoveWindow          = user32.NewProc("MoveWindow")
	procGetWindowRect       = user32.NewProc("GetWindowRect")
	procCreateFontW         = gdi32.NewProc("CreateFontW")
	procInitCommonControlsE = comctl32.NewProc("InitCommonControlsEx")
	procGetSaveFileNameW    = comdlg32.NewProc("GetSaveFileNameW")
	procSetThreadExecState  = kernel32.NewProc("SetThreadExecutionState")
)

const (
	wsOverlapped  = 0x00000000
	wsCaption     = 0x00C00000
	wsSysMenu     = 0x00080000
	wsMinimizeBox = 0x00020000
	wsChild       = 0x40000000
	wsVisible     = 0x10000000
	wsTabStop     = 0x00010000
	wsExClient    = 0x00000200

	bsPushButton    = 0x0
	bsDefPushButton = 0x1
	esAutoHScroll   = 0x80
	esReadOnly      = 0x800
	ssNoPrefix      = 0x80
	ssCenter        = 0x01
	pbsSmooth       = 0x01
	pbsMarquee      = 0x08

	wmDestroy   = 0x0002
	wmClose     = 0x0010
	wmSetFont   = 0x0030
	wmCommand   = 0x0111
	wmTimer     = 0x0113
	wmUser      = 0x0400
	pbmSetPos   = wmUser + 2
	pbmSetRange = wmUser + 6
	pbmSetMarq  = wmUser + 10
	emSetCue    = 0x1501
	bnClicked   = 0

	mbOK          = 0x00
	mbYesNo       = 0x04
	mbIconError   = 0x10
	mbIconWarning = 0x30
	mbIconInfo    = 0x40
	idYes         = 6

	gwlStyle      = ^uintptr(15) // -16
	colorBtnFace  = 15
	idcArrow      = 32512
	idiApp        = 32512
	smCxScreen    = 0
	smCyScreen    = 1
	swShow        = 5
	swHide        = 0
	iccProgress   = 0x20
	iccStandard   = 0x4000
	ofnOverwrite  = 0x00000002
	ofnHideRO     = 0x00000004
	ofnNoChDir    = 0x00000008
	ofnPathMust   = 0x00000800
	ofnNoROReturn = 0x00008000
	ofnExplorer   = 0x00080000

	esContinuous     = 0x80000000
	esSystemRequired = 0x00000001
)

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type winMsg struct {
	hwnd     uintptr
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	ptX, ptY int32
	lPrivate uint32
}

type winRect struct{ left, top, right, bottom int32 }

type initCommonControlsEx struct{ size, icc uint32 }

type openFileName struct {
	structSize    uint32
	owner         uintptr
	instance      uintptr
	filter        *uint16
	customFilter  *uint16
	maxCustFilter uint32
	filterIndex   uint32
	file          *uint16
	maxFile       uint32
	fileTitle     *uint16
	maxFileTitle  uint32
	initialDir    *uint16
	title         *uint16
	flags         uint32
	fileOffset    uint16
	fileExtension uint16
	defExt        *uint16
	custData      uintptr
	hook          uintptr
	templateName  *uint16
	reserved      uintptr
	reservedDW    uint32
	flagsEx       uint32
}

func u16(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(s)
	return p
}

// u16z encodes s, which may contain NULs, adding a terminating NUL.
func u16z(s string) []uint16 { return append(utf16.Encode([]rune(s)), 0) }

func sendMessage(hwnd uintptr, msg uint32, w, l uintptr) uintptr {
	r, _, _ := procSendMessageW.Call(hwnd, uintptr(msg), w, l)
	return r
}

func setText(hwnd uintptr, s string) {
	procSetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(u16(s))))
}

func getText(hwnd uintptr) string {
	n, _, _ := procGetWindowTextLenW.Call(hwnd)
	buf := make([]uint16, n+1)
	procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return windows.UTF16ToString(buf)
}

func enable(hwnd uintptr, on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	procEnableWindow.Call(hwnd, v)
}

func messageBox(owner uintptr, text, caption string, flags uint32) int {
	r, _, _ := procMessageBoxW.Call(owner, uintptr(unsafe.Pointer(u16(text))), uintptr(unsafe.Pointer(u16(caption))), uintptr(flags))
	return int(r)
}

func keepAwake(on bool) {
	flags := uintptr(esContinuous)
	if on {
		flags |= esSystemRequired
	}
	procSetThreadExecState.Call(flags)
}
