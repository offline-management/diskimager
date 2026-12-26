//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"offline.management/diskimager/internal/agent"
	"offline.management/diskimager/internal/uploadapi"
	"offline.management/diskimager/internal/usbstick"
)

// The tray icon talks to the service over a local pipe. Signed-in users
// (INTERACTIVE) may only ask for status, start a backup and ask for a
// driver the portal approved for this PC; the pipe refuses remote clients.
const pipeName = `\\.\pipe\offline.management-diskimager`

const pipeRejectRemoteClients = 0x00000008

type pipeRequest struct {
	Op string `json:"op"` // "status" | "backup" | "install-driver" | "usb-list" | "usb-write" | "usb-cancel"
	// install-driver: one of the status's suggestions.
	InstanceID string `json:"instanceId,omitempty"`
	PackageID  string `json:"packageId,omitempty"`
	// usb-write: the ID of one of usb-list's disks.
	Disk string `json:"disk,omitempty"`
}

type pipeResponse struct {
	agent.LocalStatus
	Version string `json:"version"`
	Error   string `json:"opError,omitempty"`
	// The restore USB stick being written (or the last one), and for
	// usb-list the USB disks.
	USB *usbJobState `json:"usb,omitempty"`
	// The travel procedure, once it was started (travel.go).
	TravelJob *travelJobState `json:"travelJob,omitempty"`
	USBDisks  []usbstick.Disk `json:"usbDisks,omitempty"`
}

func servePipe(ctx context.Context, a *agent.Agent, logf func(string, ...any)) {
	// Interactive users get read and write-data only: generic write would
	// include FILE_CREATE_PIPE_INSTANCE and let them impersonate the
	// service to other users' tray icons.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x0012018b;;;IU)")
	if err != nil {
		logf("pipe: %v", err)
		return
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	name := windows.StringToUTF16Ptr(pipeName)
	first := uint32(windows.FILE_FLAG_FIRST_PIPE_INSTANCE) // fail if someone else created the pipe
	for ctx.Err() == nil {
		h, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|first,
			windows.PIPE_TYPE_MESSAGE|windows.PIPE_READMODE_MESSAGE|windows.PIPE_WAIT|pipeRejectRemoteClients,
			windows.PIPE_UNLIMITED_INSTANCES, 64<<10, 4096, 0, sa)
		if err != nil {
			logf("pipe: %v", err)
			time.Sleep(5 * time.Second)
			continue
		}
		first = 0
		if err := windows.ConnectNamedPipe(h, nil); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			windows.CloseHandle(h)
			continue
		}
		go handlePipe(h, a, logf)
	}
}

func handlePipe(h windows.Handle, a *agent.Agent, logf func(string, ...any)) {
	defer windows.CloseHandle(h)
	defer windows.DisconnectNamedPipe(h)
	buf := make([]byte, 4096)
	var n uint32
	if err := windows.ReadFile(h, buf, &n, nil); err != nil {
		return
	}
	var req pipeRequest
	if json.Unmarshal(buf[:n], &req) != nil {
		return
	}
	var resp pipeResponse
	switch req.Op {
	case "backup":
		if err := a.StartBackup(uploadapi.OriginLocal); err != nil {
			resp.Error = err.Error()
		} else {
			logf("backup requested by the PC's user")
		}
	case "install-driver":
		user := pipeClientUser(h)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := a.RequestDriver(ctx, req.InstanceID, req.PackageID, user); err != nil {
			resp.Error = err.Error()
		}
		cancel()
	case "usb-list":
		resp.USBDisks = usbDisks()
	case "usb-write":
		// Like Windows: any signed-in user may erase a removable stick,
		// only an administrator a USB hard disk.
		if !usbRemovable(req.Disk) && !pipeClientAdmin(h) {
			resp.Error = "This is a USB hard disk, not a removable stick: only an administrator can erase it. Use a USB stick, or start this window as administrator."
		} else if err := startUSBWrite(req.Disk, pipeClientUser(h), logf); err != nil {
			resp.Error = err.Error()
		}
	case "usb-cancel":
		cancelUSBWrite()
	case "travel":
		// Any signed-in user of the laptop: it is theirs to travel with,
		// and only happens while a technician has switched travel mode on.
		if err := startTravel(a, pipeClientUser(h), logf); err != nil {
			resp.Error = err.Error()
		}
	case "status", "usb-status":
	default:
		resp.Error = "unknown request"
	}
	resp.LocalStatus, resp.Version, resp.USB, resp.TravelJob = a.Status(), appVersion, usbState(), travelState()
	out, _ := json.Marshal(resp)
	var w uint32
	windows.WriteFile(h, out, &w, nil)
	windows.FlushFileBuffers(h)
}

// servicePID is the process ID of the running DiskImager service, or 0.
// (Any user may ask the service manager for it; a SYSTEM process's own
// token is not readable by them.)
func servicePID() uint32 {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0
	}
	defer windows.CloseServiceHandle(m)
	svc, err := windows.OpenService(m, windows.StringToUTF16Ptr(serviceName), windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return 0
	}
	defer windows.CloseServiceHandle(svc)
	var st windows.SERVICE_STATUS_PROCESS
	var need uint32
	if windows.QueryServiceStatusEx(svc, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&st)), uint32(unsafe.Sizeof(st)), &need) != nil {
		return 0
	}
	return st.ProcessId
}

// askService sends one request to the service.
func askService(op string) (*pipeResponse, error) {
	return askServiceReq(pipeRequest{Op: op}, 5*time.Second)
}

// askServiceReq sends req and waits up to patience for the answer.
func askServiceReq(req pipeRequest, patience time.Duration) (*pipeResponse, error) {
	type result struct {
		r   *pipeResponse
		err error
	}
	ch := make(chan result, 1)
	go func() {
		// Identification only: a program that created the pipe name first
		// can't act as this user. And the server must be the service.
		h, err := windows.CreateFile(windows.StringToUTF16Ptr(pipeName), windows.GENERIC_READ|windows.FILE_WRITE_DATA,
			0, nil, windows.OPEN_EXISTING, windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err != nil {
			ch <- result{nil, err}
			return
		}
		f := os.NewFile(uintptr(h), pipeName)
		defer f.Close()
		var pid uint32
		if err := windows.GetNamedPipeServerProcessId(h, &pid); err != nil || pid == 0 || pid != servicePID() {
			ch <- result{nil, errors.New("the DiskImager pipe is not served by the DiskImager service")}
			return
		}
		b, _ := json.Marshal(req)
		if _, err := f.Write(b); err != nil {
			ch <- result{nil, err}
			return
		}
		buf := make([]byte, 64<<10)
		n, err := f.Read(buf)
		if err != nil {
			ch <- result{nil, err}
			return
		}
		var r pipeResponse
		if err := json.Unmarshal(buf[:n], &r); err != nil {
			ch <- result{nil, err}
			return
		}
		ch <- result{&r, nil}
	}()
	select {
	case res := <-ch:
		return res.r, res.err
	case <-time.After(patience):
		return nil, errors.New("the DiskImager service did not answer")
	}
}
