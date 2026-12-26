package dimg

// Base-relative images (format version 3, a prototype): a backup of a PC
// stores a reference in place of every 4 KiB block that the organization's
// base image (its clean Windows or gold image) already holds, wherever on
// the disk that block sits. The image stays one file; it needs its base to
// be restored, as an incremental needs its parent. Nothing is shared
// between images but the base, and nothing is ever deleted or rewritten.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"

	"github.com/klauspost/compress/zstd"
)

const (
	// RecBase: Length disk bytes come from the base image. The payload is
	// a list of 32-byte runs; disk offset is the first run's.
	RecBase byte = 5
	// BaseBlock is the unit a base image is matched in: NTFS's cluster
	// size, so a file matches wherever its clusters lie.
	BaseBlock  = 4096
	baseRunLen = 32
	baseMagic  = "DIMGBX1\n"
)

// BaseRun is one run of blocks taken from the base image.
type BaseRun struct {
	Dst, Src int64    // disk offset in this image and in the base
	Len      uint32   // bytes, a multiple of BaseBlock
	Sum      [16]byte // of the blocks' hashes (runSum): checked when the run is filled
}

func blockHash(b []byte) [16]byte {
	s := sha256.Sum256(b)
	return [16]byte(s[:16])
}

// runSum folds the hash of a run's i-th block into sum. It does not
// depend on the order blocks arrive in, and it binds each to its place.
func runSum(sum *[16]byte, h [16]byte, i uint32) {
	var b [20]byte
	copy(b[:], h[:])
	binary.LittleEndian.PutUint32(b[16:], i)
	s := sha256.Sum256(b[:])
	for k := range sum {
		sum[k] ^= s[k]
	}
}

// BaseIndex finds a block of the base image by its hash.
type BaseIndex struct {
	ents []baseEnt // sorted by hash
}

type baseEnt struct {
	h   [16]byte
	blk uint32 // disk offset / BaseBlock
}

const baseEntLen = 20

func (x *BaseIndex) Blocks() int { return len(x.ents) }

func (x *BaseIndex) find(h [16]byte) (int64, bool) {
	i := sort.Search(len(x.ents), func(i int) bool { return bytes.Compare(x.ents[i].h[:], h[:]) >= 0 })
	if i < len(x.ents) && x.ents[i].h == h {
		return int64(x.ents[i].blk) * BaseBlock, true
	}
	return 0, false
}

// BaseIndexer collects the index of a base image: use it as the output of
// VerifyStream, then call Index.
type BaseIndexer struct{ ents []baseEnt }

func (b *BaseIndexer) WriteAt(p []byte, off int64) (int, error) {
	n := len(p)
	if skip := int((BaseBlock - off%BaseBlock) % BaseBlock); skip > 0 { // to the grid
		skip = min(skip, len(p))
		p, off = p[skip:], off+int64(skip)
	}
	for ; len(p) >= BaseBlock; p, off = p[BaseBlock:], off+BaseBlock {
		if blk := off / BaseBlock; blk <= 1<<32-1 && !isZero(p[:BaseBlock]) {
			b.ents = append(b.ents, baseEnt{blockHash(p[:BaseBlock]), uint32(blk)})
		}
	}
	return n, nil
}

// Index returns the index: one entry per distinct block, its lowest place.
func (b *BaseIndexer) Index() *BaseIndex {
	e := b.ents
	sort.Slice(e, func(i, j int) bool {
		if c := bytes.Compare(e[i].h[:], e[j].h[:]); c != 0 {
			return c < 0
		}
		return e[i].blk < e[j].blk
	})
	out := e[:0]
	for i := range e {
		if i == 0 || e[i].h != e[i-1].h {
			out = append(out, e[i])
		}
	}
	return &BaseIndex{out}
}

// Save writes the index: a magic, the count, then 20-byte entries.
func (x *BaseIndex) Save(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<20)
	w.WriteString(baseMagic)
	binary.Write(w, binary.LittleEndian, uint64(len(x.ents)))
	var b [baseEntLen]byte
	for _, e := range x.ents {
		copy(b[:], e.h[:])
		binary.LittleEndian.PutUint32(b[16:], e.blk)
		w.Write(b[:])
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func LoadBaseIndex(path string) (*BaseIndex, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	var head [16]byte
	if _, err := io.ReadFull(r, head[:]); err != nil || string(head[:8]) != baseMagic {
		return nil, errors.New("dimg: not a base index")
	}
	n := binary.LittleEndian.Uint64(head[8:])
	if n > 1<<32 {
		return nil, errors.New("dimg: base index too large")
	}
	x := &BaseIndex{make([]baseEnt, n)}
	var b [baseEntLen]byte
	for i := range x.ents {
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return nil, fmt.Errorf("dimg: base index truncated: %w", err)
		}
		copy(x.ents[i].h[:], b[:16])
		x.ents[i].blk = binary.LittleEndian.Uint32(b[16:])
		if i > 0 && bytes.Compare(x.ents[i-1].h[:], x.ents[i].h[:]) >= 0 {
			return nil, errors.New("dimg: base index out of order")
		}
	}
	return x, nil
}

// BaseEncoder writes pieces relative to a base image.
type BaseEncoder struct {
	Index *BaseIndex
	enc   *zstd.Encoder
	// What it did: disk bytes taken from the base, in how many runs.
	FromBase int64
	Runs     int
}

func NewBaseEncoder(x *BaseIndex) (*BaseEncoder, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1), zstd.WithZeroFrames(true))
	if err != nil {
		return nil, err
	}
	return &BaseEncoder{Index: x, enc: enc}, nil
}

// plan splits a piece into runs of blocks the base holds and the rest. It
// returns the base record's payload and length, and the byte ranges of the
// piece to store as data; a nil payload if nothing comes from the base.
func (x *BaseIndex) plan(minRun int, data []byte) (payload []byte, total uint32, own [][2]int) {
	nb := len(data) / BaseBlock
	if nb == 0 || len(data)%BaseBlock != 0 {
		return nil, 0, nil
	}
	// src[i]: where the base holds block i, or -1.
	src := make([]int64, nb)
	hs := make([][16]byte, nb)
	for i := range src {
		src[i] = -1
		if b := data[i*BaseBlock : (i+1)*BaseBlock]; !isZero(b) {
			hs[i] = blockHash(b)
			if s, ok := x.find(hs[i]); ok {
				src[i] = s
			}
		}
	}
	// Runs: consecutive blocks that are consecutive in the base too.
	type run struct{ from, to int }
	var runs []run
	for i := 0; i < nb; {
		if src[i] < 0 {
			i++
			continue
		}
		j := i + 1
		for j < nb && src[j] == src[j-1]+BaseBlock {
			j++
		}
		runs = append(runs, run{i, j})
		i = j
	}
	// A short run alone among data is cheaper as data: a reference costs
	// as much as it saves, and splits what is around it.
	keep := runs[:0]
	for k, r := range runs {
		before := k > 0 && runs[k-1].to == r.from
		after := k+1 < len(runs) && runs[k+1].from == r.to
		if r.to-r.from >= minRun || before || after || r.from == 0 || r.to == nb {
			keep = append(keep, r)
		} else {
			for i := r.from; i < r.to; i++ {
				src[i] = -1
			}
		}
	}
	if runs = keep; len(runs) == 0 {
		return nil, 0, nil
	}
	payload = make([]byte, 0, len(runs)*baseRunLen)
	for _, r := range runs {
		var b [baseRunLen]byte
		var sum [16]byte
		for i := r.from; i < r.to; i++ {
			runSum(&sum, hs[i], uint32(i-r.from))
		}
		n := uint32(r.to-r.from) * BaseBlock
		binary.LittleEndian.PutUint32(b[0:], uint32(r.from)*BaseBlock)
		binary.LittleEndian.PutUint32(b[4:], n)
		binary.LittleEndian.PutUint64(b[8:], uint64(src[r.from]))
		copy(b[16:], sum[:])
		payload = append(payload, b[:]...)
		total += n
	}
	for i := 0; i < nb; {
		if src[i] >= 0 {
			i++
			continue
		}
		j := i
		for j < nb && src[j] < 0 {
			j++
		}
		own = append(own, [2]int{i * BaseBlock, j * BaseBlock})
		i = j
	}
	return payload, total, own
}

// baseMinRun: see plan.
const baseMinRun = 2

// fromBase makes r the records of a piece against the base: a base record
// and, in more, the piece's own data. False if nothing comes from the base.
func (r *record) fromBase(x *BaseIndex, enc *zstd.Encoder, data []byte) bool {
	if r.diskOff%BaseBlock != 0 {
		return false
	}
	payload, total, own := x.plan(baseMinRun, data)
	if payload == nil {
		return false
	}
	r.typ, r.length, r.payload, r.crc = RecBase, total, payload, crc32.Checksum(payload, castagnoli)
	for _, g := range own {
		d := data[g[0]:g[1]]
		m := record{diskOff: r.diskOff + int64(g[0]), length: uint32(len(d))}
		switch z := []byte(nil); {
		case isZero(d):
			m.typ = RecZero
		default:
			m.crc = crc32.Checksum(d, castagnoli)
			if z = enc.EncodeAll(d, make([]byte, 0, len(d)/2+64)); len(z) < len(d) {
				m.typ, m.payload = RecZstd, z
			} else {
				m.typ, m.payload = RecRaw, bytes.Clone(d) // data's buffer goes back to the pool
			}
		}
		r.more = append(r.more, m)
	}
	return true
}

// WritePiece writes the piece at disk offset off (it must not cross the
// 1 MiB grid) as Capture would: used to rewrite an existing image.
func (w *Writer) WritePiece(e *BaseEncoder, off int64, data []byte) error {
	if len(data) == 0 || len(data) > Grid || off/Grid != (off+int64(len(data))-1)/Grid {
		return fmt.Errorf("dimg: piece at %d of %d bytes crosses the grid", off, len(data))
	}
	r := record{diskOff: off, length: uint32(len(data)), piece: Piece{Off: off, Len: uint32(len(data))}}
	switch {
	case isZero(data):
		r.piece.Zero, r.typ = true, RecZero
	default:
		r.piece.Hash = fingerprint(data)
		if e.Index != nil && r.fromBase(e.Index, e.enc, data) {
			e.FromBase += int64(r.length)
			e.Runs += len(r.payload) / baseRunLen
			break
		}
		r.crc = crc32.Checksum(data, castagnoli)
		if z := e.enc.EncodeAll(data, make([]byte, 0, len(data)/2+64)); len(z) < len(data) {
			r.typ, r.payload = RecZstd, z
		} else {
			r.typ, r.payload = RecRaw, data
		}
	}
	w.man = append(w.man, r.piece)
	if err := w.writeRecord(r.typ, r.diskOff, r.length, r.crc, r.payload); err != nil {
		return err
	}
	for _, m := range r.more {
		if err := w.writeRecord(m.typ, m.diskOff, m.length, m.crc, m.payload); err != nil {
			return err
		}
	}
	return nil
}

// decodeRuns checks a RecBase record and returns its runs.
func decodeRuns(diskOff int64, length uint32, payload []byte) ([]BaseRun, error) {
	if len(payload) == 0 || len(payload)%baseRunLen != 0 || diskOff%BaseBlock != 0 {
		return nil, errors.New("bad base record")
	}
	runs := make([]BaseRun, 0, len(payload)/baseRunLen)
	var total, end uint32
	for b := payload; len(b) > 0; b = b[baseRunLen:] {
		r := BaseRun{Dst: diskOff + int64(binary.LittleEndian.Uint32(b[0:])), Len: binary.LittleEndian.Uint32(b[4:]), Src: int64(binary.LittleEndian.Uint64(b[8:]))}
		copy(r.Sum[:], b[16:])
		at := binary.LittleEndian.Uint32(b[0:])
		if r.Len == 0 || r.Len%BaseBlock != 0 || at%BaseBlock != 0 || at < end || r.Src < 0 || r.Src%BaseBlock != 0 ||
			diskOff/Grid != (r.Dst+int64(r.Len)-1)/Grid {
			return nil, errors.New("bad base run")
		}
		end = at + r.Len
		total += r.Len
		runs = append(runs, r)
	}
	if total != length {
		return nil, errors.New("base record length mismatch")
	}
	return runs, nil
}

// BaseTarget is an output that can take blocks from the base image.
type BaseTarget interface {
	io.WriterAt
	FromBase(BaseRun) error
}

// BaseFiller is the output for a base-relative image: its own records go
// straight to Out, and Fill then brings the rest from the base image.
type BaseFiller struct {
	Out  io.WriterAt
	runs []BaseRun
}

func (f *BaseFiller) WriteAt(p []byte, off int64) (int, error) { return f.Out.WriteAt(p, off) }
func (f *BaseFiller) FromBase(r BaseRun) error                 { f.runs = append(f.runs, r); return nil }
func (f *BaseFiller) Runs() int                                { return len(f.runs) }

// Fill reads the base image once, from start to end, and writes every
// block the image refers to. It fails if the base lacks a block or holds a
// different one from what the image was made against.
func (f *BaseFiller) Fill(base io.Reader, size int64, progress func(done, total int64)) (*VerifyResult, error) {
	runs := f.runs
	sort.Slice(runs, func(i, j int) bool { return runs[i].Src < runs[j].Src })
	got := make([]uint32, len(runs))
	acc := make([][16]byte, len(runs))
	fill := writerAtFunc(func(p []byte, off int64) (int, error) {
		end := off + int64(len(p))
		// A run is at most one piece long, so those that reach into
		// this record start after off - Grid.
		for i := sort.Search(len(runs), func(i int) bool { return runs[i].Src > off-Grid }); i < len(runs) && runs[i].Src < end; i++ {
			r := &runs[i]
			from, to := max(r.Src, off), min(r.Src+int64(r.Len), end)
			from += (BaseBlock - (from-r.Src)%BaseBlock) % BaseBlock // whole blocks of the run
			// The blocks are checked one by one and written in one piece:
			// a raw Windows disk takes each write as its own request.
			first := from
			for ; from+BaseBlock <= to; from += BaseBlock {
				runSum(&acc[i], blockHash(p[from-off:from-off+BaseBlock]), uint32((from-r.Src)/BaseBlock))
				got[i]++
			}
			if from > first {
				if _, err := f.Out.WriteAt(p[first-off:from-off], r.Dst+(first-r.Src)); err != nil {
					return 0, err
				}
			}
		}
		return len(p), nil
	})
	res, err := VerifyStream(base, size, fill, progress)
	if err != nil {
		return nil, fmt.Errorf("reading the base image: %w", err)
	}
	if res.FormatVersion >= BaseFormatVersion {
		return nil, fmt.Errorf("%w: the base image is itself made against a base", ErrCorrupt)
	}
	for i, r := range runs {
		if got[i] != r.Len/BaseBlock || acc[i] != r.Sum {
			return nil, fmt.Errorf("%w: the base image does not hold what disk offset %d was made from (base offset %d)", ErrCorrupt, r.Dst, r.Src)
		}
	}
	f.runs = nil
	return res, nil
}

type writerAtFunc func([]byte, int64) (int, error)

func (f writerAtFunc) WriteAt(p []byte, off int64) (int, error) { return f(p, off) }
