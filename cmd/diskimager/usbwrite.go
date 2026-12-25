//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"offline.management/diskimager/internal/cloud"
	"offline.management/diskimager/internal/uploadapi"
	"offline.management/diskimager/internal/usbstick"
	"offline.management/diskimager/internal/windisk"
)

// The service writes the restore system to a USB stick when the person at
// the PC asks for it (DiskImager.exe usb, through the pipe): it may write
// disks, they may not need to, and it writes only the portal's restore ISO,
// checked against the portal's checksum, to a disk usbstick.Check allows.

const (
	ioctlDiskUpdateProperties = 0x00070140
)

// usbJobState is the write in progress or the last one, for the window.
type usbJobState struct {
	State string    `json:"state"` // downloading | writing | verifying | done | failed | cancelled
	Disk  string    `json:"disk,omitempty"`
	Done  int64     `json:"done"`
	Total int64     `json:"total"`
	Error string    `json:"error,omitempty"`
	At    time.Time `json:"at"`
}

var usbJob struct {
	sync.Mutex
	st      *usbJobState
	cancel  context.CancelFunc
	running bool
}

func usbState() *usbJobState {
	usbJob.Lock()
	defer usbJob.Unlock()
	if usbJob.st == nil {
		return nil
	}
	c := *usbJob.st
	return &c
}

func setUSB(f func(*usbJobState)) {
	usbJob.Lock()
	f(usbJob.st)
	usbJob.Unlock()
}

func restoreUSBDir() string { return filepath.Join(dataDir(), "restore-usb") }

// usbDisks lists the PC's USB disks, each with why it may not be written.
func usbDisks() []usbstick.Disk {
	var size int64
	if st, err := os.Stat(filepath.Join(restoreUSBDir(), "omrestore.iso")); err == nil {
		size = st.Size()
	}
	if runtime.GOARCH == "arm64" {
		size = peStickNeeds
	}
	return windisk.USBDisks(size, dataDir())
}

// startUSBWrite writes the restore system to the USB disk with this ID.
func startUSBWrite(id, user string, logf func(string, ...any)) error {
	usbJob.Lock()
	defer usbJob.Unlock()
	if usbJob.running {
		return errors.New("a USB stick is being written already")
	}
	ctx, cancel := context.WithCancel(context.Background())
	usbJob.running, usbJob.cancel = true, cancel
	usbJob.st = &usbJobState{State: "downloading", At: time.Now()}
	go func() {
		defer cancel()
		var err error
		func() {
			// A bug here must fail the write, not stop the service.
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("internal error: %v", p)
					logf("restore USB: panic: %v\n%s", p, debug.Stack())
				}
			}()
			err = writeUSB(ctx, id, user, logf)
		}()
		setUSB(func(s *usbJobState) {
			switch {
			case err == nil:
				s.State = "done"
			case errors.Is(err, context.Canceled):
				s.State, s.Error = "cancelled", "Stopped. The stick is not usable until it is written again."
			default:
				s.State, s.Error = "failed", err.Error()
			}
			s.At = time.Now()
		})
		if err != nil {
			logf("restore USB: %v", err)
		}
		usbJob.Lock()
		usbJob.running = false
		usbJob.Unlock()
	}()
	return nil
}

func cancelUSBWrite() {
	usbJob.Lock()
	defer usbJob.Unlock()
	if usbJob.running && usbJob.cancel != nil {
		usbJob.cancel()
	}
}

func writeUSB(ctx context.Context, id, user string, logf func(string, ...any)) error {
	if runtime.GOARCH == "arm64" {
		// The portal's restore system does not start ARM PCs: see usbpe.go.
		return writePEStick(ctx, id, user, logf)
	}
	iso, size, sum, err := fetchRestoreISO(ctx)
	if err != nil {
		return err
	}
	var d *usbstick.Disk
	for _, x := range usbDisks() {
		if x.ID == id {
			d = &x
			break
		}
	}
	if d == nil {
		return errors.New("the USB stick was removed or changed: choose it again")
	}
	if d.Refused != "" {
		return fmt.Errorf("this disk cannot be used: %s", d.Refused)
	}
	if err := usbstick.Check(*d, size); err != nil {
		return fmt.Errorf("this disk cannot be used: %v", err)
	}
	desc := usbstick.Describe(*d)
	setUSB(func(s *usbJobState) { s.Disk, s.State, s.Done, s.Total = desc, "writing", 0, size })
	logf("restore USB: writing the restore system to disk %d, %s, for %s", d.Number, desc, nonEmptyStr(user, "the PC's user"))

	// The way balenaEtcher (etcher-sdk, Apache-2.0) writes a disk on
	// Windows, reimplemented: "diskpart clean" (it dismounts and removes
	// the stick's volumes and partition table), then the disk opened
	// exclusively with direct I/O and written at aligned offsets, its first
	// block last (usbstick.Write).
	if err := diskpartClean(ctx, d.Number, d.ID, logf); err != nil {
		return err
	}
	h, err := openExclusive(d.Number)
	if err != nil {
		return fmt.Errorf("opening the stick: %w", err)
	}
	defer windows.CloseHandle(h)
	probeDisk2(h, d.Sector, logf)
	f, err := os.Open(iso)
	if err != nil {
		return err
	}
	defer f.Close()
	usbLog = logf
	err = usbstick.Write(ctx, &handleDisk{h: h}, d.Sector, f, size, sum, func(phase string, done, total int64) {
		setUSB(func(s *usbJobState) {
			s.State, s.Done, s.Total = map[string]string{"write": "writing", "verify": "verifying"}[phase], done, total
		})
	})
	ioctl(h, ioctlDiskUpdateProperties, nil, 0) // Windows reads the new layout
	if err == nil {
		logf("restore USB: disk %d written and checked", d.Number)
	}
	return err
}

// handleDisk reads and writes a disk handle at offsets.
type handleDisk struct {
	h    windows.Handle
	seek bool // position writes by the file pointer (see WriteAt)
}

func (d *handleDisk) ReadAt(p []byte, off int64) (int, error) {
	return handleReader{h: d.h}.ReadAt(p, off)
}

func (d *handleDisk) WriteAt(p []byte, off int64) (int, error) {
	total, zero := 0, 0
	for total < len(p) {
		o := off + int64(total)
		var n uint32
		var err error
		if d.seek {
			if _, err = windows.Seek(d.h, o, 0); err == nil {
				err = windows.WriteFile(d.h, p[total:], &n, nil)
			}
		} else {
			ov := windows.Overlapped{Offset: uint32(o), OffsetHigh: uint32(o >> 32)}
			err = windows.WriteFile(d.h, p[total:], &n, &ov)
		}
		if err != nil {
			return total, fmt.Errorf("%w (Windows error %d)", err, uint32(errnoOf(err)))
		}
		if n == 0 && !d.seek {
			// Positioned by offset, Windows took nothing: position the
			// file pointer instead, from now on.
			d.seek = true
			usbLog("restore USB: a write at %s took 0 bytes; positioning by file pointer from now on", usbstick.Human(o))
		}
		if n == 0 {
			// Windows took nothing; give the stick a moment, a few times.
			if zero++; zero > 5 {
				return total, errors.New("the stick stopped taking writes (0 bytes written, 5 times)")
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		total += int(n)
	}
	return total, nil
}

// Sync flushes the stick's cache. Sticks that do not take the command
// ("Incorrect function") are not failed for it: the read-back checks them.
func (d *handleDisk) Sync() error {
	err := windows.FlushFileBuffers(d.h)
	if errors.Is(err, windows.ERROR_INVALID_FUNCTION) {
		return nil
	}
	return err
}

// fetchRestoreISO downloads the portal's restore ISO, or keeps the one
// downloaded before if it still has the portal's checksum.
func fetchRestoreISO(ctx context.Context) (path string, size int64, sum []byte, err error) {
	if cloudURL == "" {
		return "", 0, nil, errors.New("no offline.management address built in")
	}
	c, err := cloud.New(cloudURL, cloudPin)
	if err != nil {
		return "", 0, nil, err
	}
	var sums bytes.Buffer
	if _, _, err := c.Download(ctx, "/download/omrestore-SHA256SUMS", &sums); err != nil {
		return "", 0, nil, fmt.Errorf("the portal's checksums: %w", err)
	}
	if sum, err = usbstick.ChecksumFor(sums.Bytes(), "omrestore.iso"); err != nil {
		return "", 0, nil, err
	}
	dir := restoreUSBDir()
	os.MkdirAll(dir, 0o755)
	path = filepath.Join(dir, "omrestore.iso")
	if n, s, err := hashFile(path); err == nil && bytes.Equal(s, sum) {
		return path, n, sum, nil
	}
	f, err := os.Create(path + ".part")
	if err != nil {
		return "", 0, nil, err
	}
	n, got, err := c.Download(ctx, "/download/omrestore.iso", progressWriter{f})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && !bytes.Equal(got, sum) {
		err = cloud.ErrDamaged
	}
	if err != nil {
		os.Remove(path + ".part")
		return "", 0, nil, fmt.Errorf("downloading the restore system: %w", err)
	}
	os.Remove(path)
	if err := os.Rename(path+".part", path); err != nil {
		return "", 0, nil, err
	}
	return path, n, sum, nil
}

type progressWriter struct{ w io.Writer }

func (p progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	setUSB(func(s *usbJobState) { s.Done += int64(n) })
	return n, err
}

func hashFile(path string) (int64, []byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, nil, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return n, h.Sum(nil), err
}

func nonEmptyStr(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// usbCache keeps the last list of USB disks; status reports read it and
// it is refreshed in the background, so a report never waits on disks.
var usbCache struct {
	sync.Mutex
	disks      []usbstick.Disk
	at         time.Time
	refreshing bool
}

func cachedUSBDisks() []usbstick.Disk {
	usbCache.Lock()
	defer usbCache.Unlock()
	if time.Since(usbCache.at) > 15*time.Second && !usbCache.refreshing {
		usbCache.refreshing = true
		go func() {
			d := usbDisks()
			usbCache.Lock()
			usbCache.disks, usbCache.at, usbCache.refreshing = d, time.Now(), false
			usbCache.Unlock()
		}()
	}
	return usbCache.disks
}

// agentUSB is the agent's view (Config.USB): the sticks and the write.
func agentUSB() ([]uploadapi.USBStick, *uploadapi.USBWrite) {
	var sticks []uploadapi.USBStick
	for _, d := range cachedUSBDisks() {
		sticks = append(sticks, uploadapi.USBStick{ID: d.ID, Name: usbstick.Describe(d), Refused: d.Refused})
	}
	var w *uploadapi.USBWrite
	if s := usbState(); s != nil {
		w = &uploadapi.USBWrite{State: s.State, Disk: s.Disk, Done: s.Done, Total: s.Total, Error: s.Error, At: s.At}
	}
	return sticks, w
}

func errnoOf(err error) windows.Errno {
	var e windows.Errno
	if errors.As(err, &e) {
		return e
	}
	return 0
}

// usbLog is the service log, for the disk writer's notes.
var usbLog = func(string, ...any) {}

// probeDisk2 logs, for each of a few offsets, whether 4 KB can be read and
// the same bytes written back (nothing changes on the stick), and the
// length Windows gives the handle: what a failed write needs explained.
func probeDisk2(h windows.Handle, sector int, logf func(string, ...any)) {
	var parts []string
	if li, err := ioctl(h, ioctlDiskGetLengthInfo, nil, 8); err == nil && len(li) >= 8 {
		parts = append(parts, "length "+usbstick.Human(le64(li)))
	} else {
		parts = append(parts, fmt.Sprintf("length: %v", err))
	}
	n := max(4096, sector)
	for _, off := range []int64{0, 4096, 64 << 10, 1 << 20, 2 << 20, 64 << 20} {
		b := usbstick.Aligned(n)
		var got, put uint32
		ov := windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
		rerr := windows.ReadFile(h, b, &got, &ov)
		res := fmt.Sprintf("%s: read %d", usbstick.Human(off), got)
		if rerr != nil {
			res += fmt.Sprintf(" (error %d)", uint32(errnoOf(rerr)))
		} else if int(got) == n {
			ov = windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
			werr := windows.WriteFile(h, b, &put, &ov)
			res += fmt.Sprintf(", wrote back %d", put)
			if werr != nil {
				res += fmt.Sprintf(" (error %d)", uint32(errnoOf(werr)))
			}
		}
		parts = append(parts, res)
	}
	logf("restore USB: probe: %s", strings.Join(parts, "; "))
}

// diskpartClean runs "select disk N, clean, rescan" (as etcher-sdk does,
// with its retries: 5, two seconds apart), after making sure disk N is
// still the stick chosen: clean wipes whatever disk it is given.
func diskpartClean(ctx context.Context, n int, id string, logf func(string, ...any)) error {
	d, _, err := windisk.Probe(n)
	if err != nil || usbstick.Fingerprint(*d) != id || d.Bus != "USB" {
		return errors.New("the USB stick was removed or changed: choose it again")
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	script := filepath.Join(restoreUSBDir(), "diskpart.txt")
	if err := os.WriteFile(script, []byte(fmt.Sprintf("select disk %d\r\nclean\r\nrescan\r\n", n)), 0o600); err != nil {
		return err
	}
	defer os.Remove(script)
	var out []byte
	for try := 1; ; try++ {
		out, err = exec.CommandContext(ctx, filepath.Join(sys, "diskpart.exe"), "/s", script).CombinedOutput()
		if err == nil {
			logf("restore USB: diskpart cleaned disk %d", n)
			return nil
		}
		if try > 5 || ctx.Err() != nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	msg := strings.Join(strings.Fields(string(out)), " ")
	if len(msg) > 400 {
		msg = msg[len(msg)-400:]
	}
	logf("restore USB: diskpart: %v: %s", err, msg)
	if strings.Contains(msg, "Access is denied") {
		// Seen on a stick that refused writes on every PC (worn out, now
		// read-only) while other sticks wrote fine on the same PCs.
		return errors.New("this USB stick refuses to be written, even by Windows' own disk tool. " +
			"It is probably worn out or write-protected: use another stick")
	}
	return fmt.Errorf("the stick could not be cleared (diskpart: %v)", err)
}

// openExclusive opens disk n for direct (unbuffered) reading and writing,
// shared with no one; a moment after diskpart, Windows may still hold it.
func openExclusive(n int) (windows.Handle, error) {
	p, _ := windows.UTF16PtrFromString(fmt.Sprintf(`\\.\PhysicalDrive%d`, n))
	var err error
	for try := 0; try < 10; try++ {
		var h windows.Handle
		h, err = windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_NO_BUFFERING, 0)
		if err == nil {
			return h, nil
		}
		time.Sleep(time.Second)
	}
	return windows.InvalidHandle, err
}
