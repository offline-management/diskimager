//go:build windows

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"golang.org/x/sys/windows"

	"offline.management/diskimager/internal/windisk"
)

const (
	ioctlDiskGetDriveGeometryEx     = 0x000700A0
	ioctlDiskGetDriveLayoutEx       = 0x00070050
	ioctlDiskGetLengthInfo          = 0x0007405C
	ioctlVolumeGetVolumeDiskExtents = 0x00560000
	ioctlStorageQueryProperty       = 0x002D1400
	fsctlGetNtfsVolumeData          = 0x00090064
	fsctlGetVolumeBitmap            = 0x0009006F
	fsctlAllowExtendedDasdIo        = 0x00090083

	partitionStyleMBR = 0
	partitionStyleGPT = 1
)

// Well-known GPT partition type GUIDs (lower case, no braces).
var gptTypeNames = map[string]string{
	"c12a7328-f81f-11d2-ba4b-00a0c93ec93b": "EFI system partition",
	"e3c9e316-0b5c-4db8-817d-f92df00215ae": "Microsoft reserved partition",
	"ebd0a0a2-b9e5-4433-87c0-68b6b72699c7": "Basic data partition",
	"de94bba4-06d1-4d40-a16a-bfd50179d6ac": "Windows recovery partition",
	"5808c8aa-7e8f-42e0-85d2-e1e90434cfb3": "LDM metadata partition",
	"af9b60a0-1431-4f62-bc68-3311714a69ad": "LDM data partition",
	"e75caf8f-f680-4cee-afa3-b001e56efc2d": "Storage Spaces partition",
}

type volumeInfo struct {
	GUIDPath   string // \\?\Volume{...}\
	FileSystem string
	Label      string
	Paths      []string // drive letters / mount points
}

type partitionInfo struct {
	Number     uint32
	Offset     int64
	Length     int64
	TypeGUID   string // GPT
	IDGUID     string // GPT
	Attributes uint64 // GPT
	Name       string // GPT
	MBRType    uint8
	MBRBoot    bool
	Volume     *volumeInfo
}

func (p *partitionInfo) description() string {
	if p.TypeGUID != "" {
		if n, ok := gptTypeNames[p.TypeGUID]; ok {
			return n
		}
		return "GPT partition " + p.TypeGUID
	}
	return fmt.Sprintf("MBR partition type 0x%02X", p.MBRType)
}

// displayName is a short human name, e.g. "C:" or "EFI system partition".
func (p *partitionInfo) displayName() string {
	if p.Volume != nil {
		for _, s := range p.Volume.Paths {
			if len(s) == 3 && s[1] == ':' {
				return s[:2]
			}
		}
	}
	return p.description()
}

func (p *partitionInfo) isMBRContainer() bool {
	return p.TypeGUID == "" && (p.MBRType == 0x05 || p.MBRType == 0x0F || p.MBRType == 0x85)
}

type diskInfo struct {
	Number             int
	Path               string // \\.\PhysicalDriveN
	Size               int64
	LogicalSectorSize  uint32
	PhysicalSectorSize uint32
	Model              string
	Serial             string
	Bus                string
	Style              uint32
	GPTDiskID          string
	GPTUsableStart     int64
	GPTUsableLength    int64
	GPTMaxPartitions   uint32
	MBRSignature       uint32
	LayoutRaw          []byte
	Partitions         []partitionInfo // sorted by offset; unused/container entries removed
}

func (d *diskInfo) styleName() string {
	switch d.Style {
	case partitionStyleMBR:
		return "MBR"
	case partitionStyleGPT:
		return "GPT"
	}
	return "RAW"
}

func (d *diskInfo) checkSupported() error {
	if d.Style != partitionStyleMBR && d.Style != partitionStyleGPT {
		return errors.New("the system disk has no partition table")
	}
	if len(d.Partitions) == 0 {
		return errors.New("no partitions found on the system disk")
	}
	for _, p := range d.Partitions {
		switch p.TypeGUID {
		case "5808c8aa-7e8f-42e0-85d2-e1e90434cfb3", "af9b60a0-1431-4f62-bc68-3311714a69ad":
			return errors.New("dynamic disks are not supported")
		case "e75caf8f-f680-4cee-afa3-b001e56efc2d":
			return errors.New("Storage Spaces disks are not supported")
		}
		if p.TypeGUID == "" && p.MBRType == 0x42 {
			return errors.New("dynamic disks are not supported")
		}
	}
	return nil
}

func le16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
func le64(b []byte) int64  { return int64(binary.LittleEndian.Uint64(b)) }

func guidAt(b []byte) string {
	g := windows.GUID{Data1: le32(b), Data2: le16(b[4:]), Data3: le16(b[6:])}
	copy(g.Data4[:], b[8:16])
	return strings.ToLower(strings.Trim(g.String(), "{}"))
}

// handleReader implements io.ReaderAt over a synchronous device handle.
type handleReader struct {
	h    windows.Handle
	name string
}

func (r handleReader) ReadAt(p []byte, off int64) (int, error) {
	total := 0
	for total < len(p) {
		o := off + int64(total)
		ov := windows.Overlapped{Offset: uint32(o), OffsetHigh: uint32(o >> 32)}
		var n uint32
		if err := windows.ReadFile(r.h, p[total:], &n, &ov); err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
		total += int(n)
	}
	return total, nil
}

// volumesOnDisk maps partition start offsets on the given disk to volumes.
func volumesOnDisk(disk int) map[int64]*volumeInfo {
	res := map[int64]*volumeInfo{}
	buf := make([]uint16, 128)
	fh, err := windows.FindFirstVolume(&buf[0], uint32(len(buf)))
	if err != nil {
		return res
	}
	defer windows.FindVolumeClose(fh)
	for {
		name := windows.UTF16ToString(buf)
		if exts, err := volumeDiskExtents(name); err == nil && len(exts) == 1 && exts[0].Disk == disk {
			v := &volumeInfo{GUIDPath: name, Paths: volumeMountPaths(name)}
			v.FileSystem, v.Label, _ = fileSystemOf(name)
			res[exts[0].Offset] = v
		}
		if err := windows.FindNextVolume(fh, &buf[0], uint32(len(buf))); err != nil {
			break
		}
	}
	return res
}

// loadDisk reads geometry, identity, partition layout and volumes of a disk.
func loadDisk(number int) (*diskInfo, error) {
	d := &diskInfo{Number: number, Path: fmt.Sprintf(`\\.\PhysicalDrive%d`, number)}
	h, err := openDevice(d.Path, windows.GENERIC_READ)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)

	geo, err := ioctl(h, ioctlDiskGetDriveGeometryEx, nil, 256)
	if err != nil || len(geo) < 32 {
		return nil, fmt.Errorf("reading disk geometry: %v", err)
	}
	d.LogicalSectorSize = le32(geo[20:])
	d.Size = le64(geo[24:])
	if li, err := ioctl(h, ioctlDiskGetLengthInfo, nil, 8); err == nil && len(li) >= 8 {
		d.Size = le64(li)
	}
	if d.LogicalSectorSize == 0 {
		d.LogicalSectorSize = 512
	}
	d.PhysicalSectorSize = d.LogicalSectorSize

	q := make([]byte, 12) // StorageDeviceProperty, PropertyStandardQuery
	if out, err := ioctl(h, ioctlStorageQueryProperty, q, 1024); err == nil && len(out) >= 32 {
		vendor, product := cString(out, le32(out[12:])), cString(out, le32(out[16:]))
		d.Model = strings.TrimSpace(vendor + " " + product)
		d.Serial = cString(out, le32(out[24:]))
		d.Bus = windisk.BusTypeNames[le32(out[28:])]
	}
	binary.LittleEndian.PutUint32(q, 6) // StorageAccessAlignmentProperty
	if out, err := ioctl(h, ioctlStorageQueryProperty, q, 64); err == nil && len(out) >= 24 {
		if ps := le32(out[20:]); ps >= d.LogicalSectorSize {
			d.PhysicalSectorSize = ps
		}
	}

	lay, err := ioctl(h, ioctlDiskGetDriveLayoutEx, nil, 48+144*16)
	if err != nil {
		return nil, fmt.Errorf("reading partition layout: %w", err)
	}
	if err := d.parseLayout(lay); err != nil {
		return nil, err
	}

	vols := volumesOnDisk(number)
	for i := range d.Partitions {
		d.Partitions[i].Volume = vols[d.Partitions[i].Offset]
	}
	return d, nil
}

func (d *diskInfo) parseLayout(b []byte) error {
	if len(b) < 48 {
		return errors.New("short partition layout reply")
	}
	d.LayoutRaw = b
	d.Style = le32(b)
	count := int(le32(b[4:]))
	switch d.Style {
	case partitionStyleMBR:
		d.MBRSignature = le32(b[8:])
	case partitionStyleGPT:
		d.GPTDiskID = guidAt(b[8:])
		d.GPTUsableStart = le64(b[24:])
		d.GPTUsableLength = le64(b[32:])
		d.GPTMaxPartitions = le32(b[40:])
	}
	for i := 0; i < count; i++ {
		e := b[48+i*144:]
		if len(e) < 144 {
			return errors.New("truncated partition layout reply")
		}
		p := partitionInfo{Offset: le64(e[8:]), Length: le64(e[16:]), Number: le32(e[24:])}
		if p.Length <= 0 {
			continue
		}
		if le32(e) == partitionStyleGPT {
			p.TypeGUID = guidAt(e[32:])
			p.IDGUID = guidAt(e[48:])
			p.Attributes = uint64(le64(e[64:]))
			name := make([]uint16, 36)
			for j := range name {
				name[j] = le16(e[72+2*j:])
			}
			p.Name = windows.UTF16ToString(name)
			if p.TypeGUID == "00000000-0000-0000-0000-000000000000" {
				continue
			}
		} else {
			p.MBRType = e[32]
			p.MBRBoot = e[33] != 0
			if p.MBRType == 0 || p.isMBRContainer() {
				continue
			}
		}
		d.Partitions = append(d.Partitions, p)
	}
	sort.Slice(d.Partitions, func(i, j int) bool { return d.Partitions[i].Offset < d.Partitions[j].Offset })
	for i := 1; i < len(d.Partitions); i++ {
		prev := d.Partitions[i-1]
		if d.Partitions[i].Offset < prev.Offset+prev.Length {
			return fmt.Errorf("partitions %d and %d overlap", prev.Number, d.Partitions[i].Number)
		}
	}
	if n := len(d.Partitions); n > 0 && d.Partitions[n-1].Offset+d.Partitions[n-1].Length > d.Size {
		return errors.New("a partition extends beyond the end of the disk")
	}
	return nil
}

// systemDisk finds the volume holding Windows and the disk it lives on.
func systemDisk() (winVolume string, disk *diskInfo, err error) {
	winDir, err := windows.GetWindowsDirectory()
	if err != nil {
		return "", nil, err
	}
	winVolume, err = volumeGUIDPath(winDir)
	if err != nil {
		return "", nil, err
	}
	exts, err := volumeDiskExtents(winVolume)
	if err != nil {
		return "", nil, fmt.Errorf("locating the Windows volume on disk: %w", err)
	}
	if len(exts) != 1 {
		return "", nil, fmt.Errorf("the Windows volume spans %d disks; this is not supported", len(exts))
	}
	disk, err = loadDisk(exts[0].Disk)
	if err != nil {
		return "", nil, err
	}
	return winVolume, disk, nil
}

func (d *diskInfo) summary() string {
	var parts []string
	for _, p := range d.Partitions {
		parts = append(parts, p.displayName())
	}
	model := d.Model
	if model == "" {
		model = "unknown model"
	}
	return fmt.Sprintf("Disk %d · %s · %s · %s · %s", d.Number, model, humanBytes(d.Size), d.styleName(), strings.Join(parts, ", "))
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// The disk helpers DiskImager shares with Clean Install.
var (
	openDevice        = windisk.OpenDevice
	ioctl             = windisk.IOCTL
	volumeGUIDPath    = windisk.VolumeGUIDPath
	fileSystemOf      = windisk.FileSystemOf
	volumeDiskExtents = windisk.VolumeDiskExtents
	volumeMountPaths  = windisk.VolumeMountPaths
	cString           = windisk.CString
	volumePathRoot    = windisk.VolumePathRoot
)
