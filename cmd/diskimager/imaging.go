//go:build windows

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"offline.management/diskimager/internal/winsys"

	"offline.management/diskimager/internal/dimg"
)

const (
	methodSnapshotAllocated = "snapshot-allocated" // VSS snapshot, NTFS allocated clusters only
	methodSnapshotFull      = "snapshot-full"      // VSS snapshot, every sector
	methodRaw               = "raw"                // read straight from the physical disk

	smallGap      = 16 << 20 // gaps up to this size are captured whole
	gapEdge       = 1 << 20  // larger gaps: this much at each end
	mergeGapBytes = 256 << 10
)

// progressState is shared between the imaging goroutine and the UI timer.
type progressState struct {
	mu        sync.Mutex
	phase     string
	busy      bool // indeterminate progress
	total     int64
	copyStart time.Time
	done      atomic.Int64

	// Cloud uploads.
	code         string // claim code, "XXXX-XXXX"
	claimURL     string
	claimedBy    string
	waitingClaim bool // paused at the anonymous limit
	waitingNet   bool // paused until the network returns
}

func (p *progressState) setWaitingNet(on bool) {
	p.mu.Lock()
	p.waitingNet = on
	p.mu.Unlock()
}

func (p *progressState) netWaiting() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitingNet
}

func (p *progressState) setClaim(code, url string) {
	p.mu.Lock()
	p.code, p.claimURL = code, url
	p.mu.Unlock()
}

func (p *progressState) setClaimedBy(who string) {
	p.mu.Lock()
	p.claimedBy = who
	p.mu.Unlock()
}

func (p *progressState) setWaitingClaim(on bool) {
	p.mu.Lock()
	p.waitingClaim = on
	p.mu.Unlock()
}

func (p *progressState) claim() (code, url, by string, waiting bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code, p.claimURL, p.claimedBy, p.waitingClaim
}

func (p *progressState) set(phase string, busy bool) {
	p.mu.Lock()
	p.phase, p.busy = phase, busy
	p.mu.Unlock()
}

func (p *progressState) startCopy(total int64) {
	p.mu.Lock()
	p.phase, p.busy, p.total, p.copyStart = "Imaging", false, total, time.Now()
	p.mu.Unlock()
}

func (p *progressState) snapshot() (phase string, busy bool, done, total int64, start time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.phase, p.busy, p.done.Load(), p.total, p.copyStart
}

// ---- metadata written into the image header ----

type osMeta = winsys.OSVersion

type diskMeta struct {
	Number             int    `json:"number"`
	Size               int64  `json:"size"`
	LogicalSectorSize  uint32 `json:"logicalSectorSize"`
	PhysicalSectorSize uint32 `json:"physicalSectorSize"`
	Model              string `json:"model"`
	Serial             string `json:"serial"`
	Bus                string `json:"bus"`
	PartitionStyle     string `json:"partitionStyle"`
	GPTDiskID          string `json:"gptDiskId,omitempty"`
	GPTUsableStart     int64  `json:"gptUsableStart,omitempty"`
	GPTUsableLength    int64  `json:"gptUsableLength,omitempty"`
	GPTMaxPartitions   uint32 `json:"gptMaxPartitions,omitempty"`
	MBRSignature       uint32 `json:"mbrSignature,omitempty"`
	// DRIVE_LAYOUT_INFORMATION_EX exactly as returned by Windows.
	LayoutRaw []byte `json:"driveLayoutInformationEx"`
}

type partMeta struct {
	Number        uint32   `json:"number"`
	Offset        int64    `json:"offset"`
	Length        int64    `json:"length"`
	Description   string   `json:"description"`
	TypeGUID      string   `json:"typeGuid,omitempty"`
	IDGUID        string   `json:"idGuid,omitempty"`
	Attributes    uint64   `json:"attributes,omitempty"`
	Name          string   `json:"name,omitempty"`
	MBRType       uint8    `json:"mbrType,omitempty"`
	MBRBoot       bool     `json:"mbrBoot,omitempty"`
	FileSystem    string   `json:"fileSystem,omitempty"`
	Label         string   `json:"label,omitempty"`
	MountPaths    []string `json:"mountPaths,omitempty"`
	Method        string   `json:"method"`
	ClusterSize   uint32   `json:"clusterSize,omitempty"`
	CapturedBytes int64    `json:"capturedBytes"`
	ZeroedBytes   int64    `json:"zeroedBytes,omitempty"` // excluded files stored as zeros
}

type regionMeta struct {
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	What   string `json:"what"`
}

type imageMeta struct {
	Tool         string       `json:"tool"`
	ToolVersion  string       `json:"toolVersion"`
	CreatedUTC   time.Time    `json:"createdUtc"`
	Computer     string       `json:"computer"`
	OS           osMeta       `json:"os"`
	Consistency  string       `json:"consistency"`
	Disk         diskMeta     `json:"disk"`
	Partitions   []partMeta   `json:"partitions"`
	OtherRegions []regionMeta `json:"otherRegions"`
	Warnings     []string     `json:"warnings,omitempty"`
	dimg.Lineage
}

func readOSInfo() osMeta { return winsys.ReadOSVersion() }

// ---- NTFS allocation ----

func ntfsClusters(h windows.Handle) (clusterSize uint32, totalClusters int64, err error) {
	out, err := ioctl(h, fsctlGetNtfsVolumeData, nil, 512)
	if err != nil {
		return 0, 0, err
	}
	if len(out) < 48 {
		return 0, 0, errors.New("short NTFS volume data reply")
	}
	totalClusters, clusterSize = le64(out[16:]), le32(out[44:])
	if clusterSize == 0 || clusterSize&(clusterSize-1) != 0 || totalClusters <= 0 {
		return 0, 0, fmt.Errorf("implausible NTFS geometry: cluster %d, clusters %d", clusterSize, totalClusters)
	}
	return clusterSize, totalClusters, nil
}

// volumeBitmap returns the allocation bitmap (bit set = cluster in use).
func volumeBitmap(h windows.Handle, totalClusters int64) ([]byte, error) {
	bm := make([]byte, (totalClusters+7)/8)
	out := make([]byte, 16+8<<20)
	var in [8]byte
	var start int64
	for start < totalClusters {
		binary.LittleEndian.PutUint64(in[:], uint64(start))
		var ret uint32
		err := windows.DeviceIoControl(h, fsctlGetVolumeBitmap, &in[0], 8, &out[0], uint32(len(out)), &ret, nil)
		if err != nil && err != windows.ERROR_MORE_DATA {
			return nil, err
		}
		if ret < 16 {
			return nil, errors.New("short volume bitmap reply")
		}
		sLcn, size := le64(out[0:]), le64(out[8:])
		if sLcn%8 != 0 || sLcn > start {
			return nil, fmt.Errorf("unexpected bitmap start LCN %d (asked %d)", sLcn, start)
		}
		n := min(size, int64(ret-16)*8)
		if n <= 0 {
			return nil, errors.New("empty volume bitmap reply")
		}
		copy(bm[sLcn/8:], out[16:16+(n+7)/8])
		start = sLcn + n
		if err == nil {
			break
		}
	}
	return bm, nil
}

// planSnapshot plans the extents of a partition read through its shadow copy.
func planSnapshot(h windows.Handle, root string, p *partitionInfo, phys handleReader, logf func(string, ...any)) ([]dimg.Extent, string, uint32, int64) {
	src := handleReader{h: h, name: p.displayName() + " snapshot"}
	full := []dimg.Extent{{Src: src, DiskOff: p.Offset, Length: p.Length, Label: src.name}}
	if p.Volume.FileSystem != "NTFS" {
		return full, methodSnapshotFull, 0, 0
	}
	// Let reads reach sectors past the end of the file system (NTFS keeps
	// its backup boot sector there).
	var ret uint32
	windows.DeviceIoControl(h, fsctlAllowExtendedDasdIo, nil, 0, nil, 0, &ret, nil)

	cs, total, err := ntfsClusters(h)
	if err == nil && total*int64(cs) > p.Length {
		err = fmt.Errorf("file system (%d bytes) larger than partition (%d bytes)", total*int64(cs), p.Length)
	}
	var bm []byte
	if err == nil {
		bm, err = volumeBitmap(h, total)
	}
	if err != nil {
		logf("%s: cannot read the NTFS allocation map (%v); copying every sector", p.displayName(), err)
		return full, methodSnapshotFull, 0, 0
	}
	c := int64(cs)
	// Files Windows rewrites all the time and never needs back are stored
	// as zeros: they would otherwise fill every incremental.
	keep, zeroed := dimg.SplitRuns(dimg.AllocatedRuns(bm, total, mergeGapBytes/c), volatileClusters(root, total, p.displayName(), logf))
	var exts []dimg.Extent
	var zeroBytes int64
	for _, r := range keep {
		exts = append(exts, dimg.Extent{Src: src, SrcOff: r[0] * c, DiskOff: p.Offset + r[0]*c, Length: (r[1] - r[0]) * c, Label: src.name})
	}
	for _, r := range zeroed {
		exts = append(exts, dimg.Extent{Src: zeroSource{}, DiskOff: p.Offset + r[0]*c, Length: (r[1] - r[0]) * c, Label: src.name + " (excluded file)"})
		zeroBytes += (r[1] - r[0]) * c
	}
	sort.Slice(exts, func(i, j int) bool { return exts[i].DiskOff < exts[j].DiskOff })
	if fsEnd := total * c; fsEnd < p.Length {
		exts = append(exts, dimg.Extent{
			Src: src, SrcOff: fsEnd, DiskOff: p.Offset + fsEnd, Length: p.Length - fsEnd,
			Alt: phys, AltOff: p.Offset + fsEnd, Label: src.name + " (end of partition)",
		})
	}
	return exts, methodSnapshotAllocated, cs, zeroBytes
}

// zeroSource reads as zeros.
type zeroSource struct{}

func (zeroSource) ReadAt(p []byte, _ int64) (int, error) { clear(p); return len(p), nil }

// vssDiffArea marks the files in System Volume Information that hold
// shadow copy (restore point) data.
const vssDiffArea = "{3808876b-c176-4e48-b7ae-04046e6cc752}"

// volatileClusters returns the sorted cluster ranges of the paging,
// hibernation and swap files and of the shadow copy storage, as seen in the
// snapshot mounted at root.
func volatileClusters(root string, total int64, vol string, logf func(string, ...any)) [][2]int64 {
	files := []string{`\pagefile.sys`, `\hiberfil.sys`, `\swapfile.sys`}
	if ents, err := os.ReadDir(root + `\System Volume Information`); err == nil {
		for _, e := range ents {
			if strings.Contains(strings.ToLower(e.Name()), vssDiffArea) {
				files = append(files, `\System Volume Information\`+e.Name())
			}
		}
	}
	var all [][2]int64
	for _, f := range files {
		runs, err := fileClusters(root + f)
		if err != nil {
			if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
				logf("%s: cannot map %s (%v); it is copied", vol, f, err)
			}
			continue
		}
		var n int64
		for _, r := range runs {
			if r[0] >= 0 && r[1] <= total && r[0] < r[1] {
				all = append(all, r)
				n += r[1] - r[0]
			}
		}
		if n > 0 {
			logf("%s: %s (%d clusters) is stored as zeros", vol, f, n)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i][0] < all[j][0] })
	return all
}

const fsctlGetRetrievalPointers = 0x00090073

// fileClusters returns the [start, end) cluster runs a file occupies.
func fileClusters(path string) ([][2]int64, error) {
	h, err := windows.CreateFile(u16(path), windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)
	var runs [][2]int64
	out := make([]byte, 64<<10)
	var vcn int64
	for {
		var in [8]byte
		binary.LittleEndian.PutUint64(in[:], uint64(vcn))
		var ret uint32
		err := windows.DeviceIoControl(h, fsctlGetRetrievalPointers, &in[0], 8, &out[0], uint32(len(out)), &ret, nil)
		if err == windows.ERROR_HANDLE_EOF {
			return runs, nil // empty file
		}
		if err != nil && err != windows.ERROR_MORE_DATA {
			return nil, err
		}
		if ret < 16 {
			return nil, errors.New("short retrieval pointers reply")
		}
		count := int(le32(out[0:]))
		prev := int64(le64(out[8:]))
		if 16+count*16 > int(ret) {
			return nil, errors.New("bad retrieval pointers reply")
		}
		for i := range count {
			next, lcn := int64(le64(out[16+16*i:])), int64(le64(out[24+16*i:]))
			if lcn >= 0 && next > prev {
				runs = append(runs, [2]int64{lcn, lcn + next - prev})
			}
			prev = next
		}
		if err == nil || count == 0 {
			return runs, nil
		}
		vcn = prev
	}
}

// gapRegions returns the disk areas outside partitions worth capturing:
// partition tables, boot code, the GPT backup and small alignment gaps.
func gapRegions(d *diskInfo) []regionMeta {
	var res []regionMeta
	add := func(a, b int64, what string) {
		if b-a <= 0 {
			return
		}
		if b-a <= smallGap {
			res = append(res, regionMeta{a, b - a, what})
			return
		}
		res = append(res, regionMeta{a, gapEdge, what + " (start)"}, regionMeta{b - gapEdge, gapEdge, what + " (end)"})
	}
	prev := int64(0)
	for i, p := range d.Partitions {
		what := "gap"
		if i == 0 {
			what = "disk start (partition table)"
		}
		add(prev, p.Offset, what)
		prev = p.Offset + p.Length
	}
	add(prev, d.Size, "disk end (backup partition table)")
	return res
}

type imageResult struct {
	Path     string
	FileSize int64
	Captured int64
	Elapsed  time.Duration
	Warnings int
	SHA256   []byte
	Manifest dimg.Manifest
	Changed  int64 // incremental: disk bytes stored (changed since the parent)
}

// runImage captures the system disk into dest.
func runImage(ctx context.Context, dest *destination, prog *progressState, lg *logger) (*imageResult, error) {
	started := time.Now()
	prog.set("Preparing", true)
	lg.Printf("%s %s", appName, appVersion)
	lg.Printf("destination: %s", dest)
	if err := enableBackupPrivilege(); err != nil {
		lg.Printf("cannot enable the backup privilege (%v); some system files may be copied in full", err)
	}
	cleanupOrphanShadows(lg.Printf)

	osi := readOSInfo()
	lg.Printf("OS: %s %s (%s) build %d.%d", osi.ProductName, osi.DisplayVersion, osi.EditionID, osi.Build, osi.UBR)

	winVol, disk, err := systemDisk()
	if err != nil {
		return nil, err
	}
	if err := disk.checkSupported(); err != nil {
		return nil, err
	}
	lg.Printf("source: %s (serial %q, bus %s, %d bytes, sectors %d/%d)", disk.summary(), disk.Serial, disk.Bus, disk.Size, disk.LogicalSectorSize, disk.PhysicalSectorSize)
	for _, p := range disk.Partitions {
		fs := "-"
		if p.Volume != nil {
			fs = fmt.Sprintf("%s %q %v", p.Volume.FileSystem, p.Volume.Label, p.Volume.Paths)
		}
		lg.Printf("  partition %d: offset %d length %d (%s) %s", p.Number, p.Offset, p.Length, p.description(), fs)
	}
	prog.set("Checking destination", true)
	if err := dest.preflight(ctx, disk, osi, prog, lg); err != nil {
		return nil, err
	}

	physH, err := openDevice(disk.Path, windows.GENERIC_READ)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(physH)
	phys := handleReader{h: physH, name: disk.Path}

	var warnings []string
	warn := func(format string, args ...any) {
		s := fmt.Sprintf(format, args...)
		warnings = append(warnings, s)
		lg.Printf("WARNING: %s", s)
	}

	// 1. Snapshot every NTFS/ReFS volume on the disk, back to back, with
	// the registry on disk first so the snapshot holds recent changes.
	flushRegistry(lg.Printf)
	var handles []windows.Handle
	shadows := map[int]*shadowCopy{}
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			for _, h := range handles {
				windows.CloseHandle(h)
			}
			if len(shadows) > 0 {
				prog.set("Removing snapshots", true)
			}
			for _, s := range shadows {
				if err := deleteShadow(s.ID); err != nil {
					lg.Printf("could not remove shadow copy %s: %v", s.ID, err)
				} else {
					lg.Printf("removed shadow copy %s", s.ID)
				}
			}
		})
	}
	defer cleanup()

	for i := range disk.Partitions {
		p := &disk.Partitions[i]
		if p.Volume == nil || (p.Volume.FileSystem != "NTFS" && p.Volume.FileSystem != "ReFS") {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		isWin := strings.EqualFold(p.Volume.GUIDPath, winVol)
		prog.set("Creating snapshot of "+p.displayName(), true)
		s, err := createShadow(p.Volume.GUIDPath)
		if err != nil {
			if isWin {
				return nil, fmt.Errorf("could not snapshot the Windows volume: %w", err)
			}
			warn("%s: %v; it will be copied directly from the disk", p.displayName(), err)
			continue
		}
		shadows[i] = s
		lg.Printf("%s: shadow copy %s at %s", p.displayName(), s.ID, s.Device)
	}

	// 2. Plan what to read.
	prog.set("Analyzing disk", true)
	var exts []dimg.Extent
	var parts []partMeta
	for i := range disk.Partitions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p := &disk.Partitions[i]
		pm := partMeta{
			Number: p.Number, Offset: p.Offset, Length: p.Length, Description: p.description(),
			TypeGUID: p.TypeGUID, IDGUID: p.IDGUID, Attributes: p.Attributes, Name: p.Name,
			MBRType: p.MBRType, MBRBoot: p.MBRBoot,
		}
		if p.Volume != nil {
			pm.FileSystem, pm.Label, pm.MountPaths = p.Volume.FileSystem, p.Volume.Label, p.Volume.Paths
		}
		var pe []dimg.Extent
		if s := shadows[i]; s != nil {
			h, err := openDevice(s.Device, windows.GENERIC_READ)
			if err != nil {
				if strings.EqualFold(p.Volume.GUIDPath, winVol) {
					return nil, err
				}
				warn("%s: cannot open snapshot (%v); it will be copied directly from the disk", p.displayName(), err)
			} else {
				handles = append(handles, h)
				pe, pm.Method, pm.ClusterSize, pm.ZeroedBytes = planSnapshot(h, s.Device, p, phys, lg.Printf)
			}
		}
		if pe == nil {
			if p.Volume != nil && len(p.Volume.Paths) > 0 && !strings.HasPrefix(p.Volume.FileSystem, "FAT") {
				warn("%s is mounted and copied without a snapshot; its contents may be inconsistent", p.displayName())
			}
			pe = []dimg.Extent{{Src: phys, SrcOff: p.Offset, DiskOff: p.Offset, Length: p.Length, Label: p.displayName()}}
			pm.Method = methodRaw
		}
		for _, e := range pe {
			pm.CapturedBytes += e.Length
		}
		lg.Printf("%s: method %s, %s to read in %d extents", p.displayName(), pm.Method, humanBytes(pm.CapturedBytes), len(pe))
		exts = append(exts, pe...)
		parts = append(parts, pm)
	}
	regions := gapRegions(disk)
	for _, r := range regions {
		exts = append(exts, dimg.Extent{Src: phys, SrcOff: r.Offset, DiskOff: r.Offset, Length: r.Length, Label: r.What})
		lg.Printf("region: %s at %d, %d bytes", r.What, r.Offset, r.Length)
	}
	sort.SliceStable(exts, func(i, j int) bool { return exts[i].DiskOff < exts[j].DiskOff })
	var total int64
	for _, e := range exts {
		total += e.Length
	}

	host, _ := os.Hostname()
	meta := imageMeta{
		Tool: appName, ToolVersion: appVersion, CreatedUTC: started.UTC().Truncate(time.Second),
		Computer: host, OS: osi,
		Consistency: "crash-consistent: Volume Shadow Copy snapshots (ClientAccessible context, no VSS writers)",
		Disk: diskMeta{
			Number: disk.Number, Size: disk.Size, LogicalSectorSize: disk.LogicalSectorSize,
			PhysicalSectorSize: disk.PhysicalSectorSize, Model: disk.Model, Serial: disk.Serial, Bus: disk.Bus,
			PartitionStyle: disk.styleName(), GPTDiskID: disk.GPTDiskID, GPTUsableStart: disk.GPTUsableStart,
			GPTUsableLength: disk.GPTUsableLength, GPTMaxPartitions: disk.GPTMaxPartitions,
			MBRSignature: disk.MBRSignature, LayoutRaw: disk.LayoutRaw,
		},
		Partitions: parts, OtherRegions: regions, Warnings: warnings,
		Lineage: dest.plan.Lineage,
	}
	if meta.Kind == "" {
		meta.Kind = dimg.KindFull
	}
	if meta.Parent != nil {
		lg.Printf("incremental on %s: only data changed since that backup is stored", meta.Parent.ID)
	}
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, err
	}

	lg.Printf("data to read: %s", humanBytes(total))

	// 3. Copy.
	sink, err := dest.open(ctx, total, prog, lg)
	if err != nil {
		return nil, fmt.Errorf("creating image: %w", err)
	}
	newWriter := dimg.NewWriter
	if dest.plan.Base != nil {
		newWriter = dimg.NewBaseWriter
	}
	w, err := newWriter(sink, metaJSON)
	if err != nil {
		return nil, fmt.Errorf("creating image: %w", err)
	}
	prog.startCopy(total)
	copyStart := time.Now()
	err = dimg.Capture(ctx, w, exts, dimg.CaptureOptions{
		Progress: func(n int64) { prog.done.Add(n) },
		Logf:     lg.Printf,
		Prev:     dest.plan.Prev,
		Base:     dest.plan.Base,
	})
	if err != nil {
		w.Abort()
		return nil, err
	}
	copyTime := time.Since(copyStart)
	cleanup()

	if dest.Remote != nil || dest.Cloud != nil {
		prog.set("Waiting for the server to finish checking the image", true)
	} else {
		prog.set("Finishing", true)
	}
	tr, size, err := w.Finish()
	if err != nil {
		return nil, fmt.Errorf("finishing image: %w", err)
	}
	lg.Printf("captured %s in %d records (%s zeros) into a %s image in %s (%.0f MB/s); stored as %s",
		humanBytes(tr.CapturedBytes), tr.Records, humanBytes(tr.ZeroBytes), humanBytes(size),
		copyTime.Round(time.Second), float64(tr.CapturedBytes)/1e6/max(copyTime.Seconds(), 0.001), dest.storedAs())
	if meta.Parent != nil {
		lg.Printf("incremental: %s of %s changed since the previous backup", humanBytes(tr.CapturedBytes), humanBytes(total))
	}
	if meta.Base != nil {
		lg.Printf("base image: %s of %s of disk data came from it and was not uploaded", humanBytes(tr.BaseBytes), humanBytes(tr.CapturedBytes-tr.ZeroBytes))
	}
	return &imageResult{Path: dest.storedAs(), FileSize: size, Captured: tr.CapturedBytes, Elapsed: time.Since(started),
		Warnings: len(warnings), SHA256: w.SHA256(), Manifest: w.Manifest(), Changed: tr.CapturedBytes}, nil
}

func freeSpace(dir string) (int64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var avail, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &total, &free); err != nil {
		return 0, err
	}
	return int64(avail), nil
}

// checkTarget rejects destinations that would make the image unusable.
func checkTarget(target string, disk *diskInfo) error {
	dir := filepath.Dir(target)
	if strings.HasPrefix(dir, `\\`) && !strings.HasPrefix(dir, `\\?\`) {
		return nil // network share
	}
	root, err := volumePathRoot(dir)
	if err != nil {
		return err
	}
	if fs, _, err := fileSystemOf(root); err == nil && strings.HasPrefix(fs, "FAT") {
		return fmt.Errorf("the drive %s is formatted %s, which cannot hold files larger than 4 GB. Use a drive formatted NTFS or exFAT", root, fs)
	}
	vol, err := volumeGUIDPath(root)
	if err != nil {
		return err
	}
	exts, err := volumeDiskExtents(vol)
	if err != nil {
		return nil // e.g. virtual volumes; nothing to compare
	}
	for _, e := range exts {
		if e.Disk == disk.Number {
			return fmt.Errorf("%s is on the disk being imaged (Disk %d). Save the image to a different drive, such as the external drive", root, disk.Number)
		}
	}
	return nil
}

// ---- log file ----

type logger struct {
	mu sync.Mutex
	f  *os.File
}

func newLogger(path string) *logger {
	f, _ := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	return &logger{f: f}
}

func (l *logger) Printf(format string, args ...any) {
	if l == nil || l.f == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.f, "%s %s\r\n", time.Now().Format("2006-01-02 15:04:05.000"), fmt.Sprintf(format, args...))
}

func (l *logger) Close() {
	if l != nil && l.f != nil {
		l.f.Close()
	}
}

// enableBackupPrivilege switches on SeBackupPrivilege, which SYSTEM and
// administrators hold but have off by default. With it, files such as
// hiberfil.sys and the shadow copy storage can be opened (with backup
// semantics) despite their permissions, to find where they are on disk.
func enableBackupPrivilege() error { return winsys.EnablePrivilege("SeBackupPrivilege") }
