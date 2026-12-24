//go:build windows

package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"offline.management/diskimager/internal/diag"
	api "offline.management/diskimager/internal/uploadapi"
)

// diagnose answers a read-only diagnostic from the portal. What may be
// read is decided by internal/diag; this only does the reading.
func diagnose(ctx context.Context, d api.Diagnostic) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var out string
	var err error
	switch d.Kind {
	case api.DiagFile:
		out, err = diagFiles(d)
	case api.DiagList:
		out, err = diagList(d)
	case api.DiagDrivers:
		out, err = pnputilList(ctx, "/enum-drivers")
	case api.DiagDevices:
		args := []string{"/enum-devices", "/drivers"}
		if strings.EqualFold(d.Path, "problem") {
			args = append(args, "/problem")
		}
		out, err = pnputilList(ctx, args...)
	case api.DiagRegistry:
		out, err = diagRegistry(d)
	default:
		return "", fmt.Errorf("unknown diagnostic %q", d.Kind)
	}
	if err != nil || d.Kind == api.DiagFile {
		return out, err // files are filtered per file
	}
	return diag.Filter(out, d.Pattern)
}

func sysDrive() string {
	if d := os.Getenv("SystemDrive"); len(d) == 2 {
		return d
	}
	return "C:"
}

// allowedReal checks a path after following links and junctions, so a
// link inside an allowed folder cannot lead out of it.
func allowedReal(p string) error {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return err
	}
	if !strings.EqualFold(filepath.VolumeName(real), sysDrive()) || !diag.InRoots(strings.TrimLeft(real[2:], `\`)) {
		return fmt.Errorf("%s leads outside the folders diagnostics may read", p)
	}
	return nil
}

func diagFiles(d api.Diagnostic) (string, error) {
	p, err := diag.CleanPath(d.Path, sysDrive())
	if err != nil {
		return "", err
	}
	matches, err := filepath.Glob(p)
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("%s: not found", p)
	}
	sort.Strings(matches)
	tail := d.Tail
	if tail <= 0 {
		tail = diag.DefaultTail
	}
	tail = min(tail, api.MaxDiagnosticOutput)
	var out strings.Builder
	for i, m := range matches {
		if i == 20 {
			fmt.Fprintf(&out, "(%d more files not shown)\n", len(matches)-i)
			break
		}
		if len(matches) > 1 {
			fmt.Fprintf(&out, "===== %s\n", m)
		}
		text, err := readTail(m, tail)
		if err == nil {
			text, err = diag.Filter(text, d.Pattern)
		}
		if err != nil {
			fmt.Fprintf(&out, "%s: %v\n", m, err)
			continue
		}
		out.WriteString(text)
	}
	return out.String(), nil
}

// readTail reads at most n bytes from the end of a file, keeping a UTF-16
// file's byte order mark so it still decodes.
func readTail(p string, n int64) (string, error) {
	if err := allowedReal(p); err != nil {
		return "", err
	}
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", errors.New("is a folder (use a listing)")
	}
	head := make([]byte, 2)
	io.ReadFull(f, head)
	off := max(st.Size()-n, 0)
	if off%2 == 1 {
		off++ // stay on a UTF-16 character boundary
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(f, n))
	if err != nil {
		return "", err
	}
	if off > 0 && head[0] == 0xff && head[1] == 0xfe {
		b = append([]byte{0xff, 0xfe}, b...)
	}
	text := diag.Decode(b)
	if off > 0 {
		text = fmt.Sprintf("(last %d of %d bytes)\n", st.Size()-off, st.Size()) + text
	}
	return text, nil
}

func diagList(d api.Diagnostic) (string, error) {
	p, err := diag.CleanPath(d.Path, sysDrive())
	if err != nil {
		return "", err
	}
	matches, err := filepath.Glob(p)
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("%s: not found", p)
	}
	var out strings.Builder
	n := 0
	for _, m := range matches {
		if err := allowedReal(m); err != nil {
			fmt.Fprintf(&out, "%s: %v\n", m, err)
			continue
		}
		st, err := os.Stat(m)
		if err != nil {
			fmt.Fprintf(&out, "%s: %v\n", m, err)
			continue
		}
		if !st.IsDir() || len(matches) > 1 {
			fmt.Fprintf(&out, "%s  %12d  %s%s\n", st.ModTime().Format("2006-01-02 15:04:05"), st.Size(), m, map[bool]string{true: `\`}[st.IsDir()])
			n++
			continue
		}
		// One folder: its entries, and one level of subfolders.
		err = filepath.WalkDir(m, func(q string, e os.DirEntry, err error) error {
			if err != nil {
				fmt.Fprintf(&out, "%s: %v\n", q, err)
				return nil
			}
			if q == m {
				return nil
			}
			if n >= 5000 {
				return filepath.SkipAll
			}
			info, ierr := e.Info()
			if ierr != nil {
				return nil
			}
			rel, _ := filepath.Rel(m, q)
			fmt.Fprintf(&out, "%s  %12d  %s%s\n", info.ModTime().Format("2006-01-02 15:04:05"), info.Size(), rel, map[bool]string{true: `\`}[e.IsDir()])
			n++
			if e.IsDir() && strings.Count(rel, `\`) >= 1 {
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			return out.String(), err
		}
	}
	if n >= 5000 {
		out.WriteString("(stopped at 5000 entries)\n")
	}
	return out.String(), nil
}

func pnputilList(ctx context.Context, args ...string) (string, error) {
	winDir, _ := windows.GetSystemWindowsDirectory()
	out, err := hiddenCmd(ctx, filepath.Join(winDir, "System32", "pnputil.exe"), args...).CombinedOutput()
	return diag.Decode(out), err
}

func diagRegistry(d api.Diagnostic) (string, error) {
	k, err := diag.CleanKey(d.Path)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	var walk func(path string, depth int) error
	walk = func(path string, depth int) error {
		key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.READ)
		if err != nil {
			return fmt.Errorf(`HKLM\%s: %w`, path, err)
		}
		defer key.Close()
		fmt.Fprintf(&out, "[HKLM\\%s]\n", path)
		names, _ := key.ReadValueNames(0)
		sort.Strings(names)
		for _, n := range names {
			fmt.Fprintf(&out, "  %s = %s\n", cmp.Or(n, "(Default)"), regValue(key, n))
		}
		subs, _ := key.ReadSubKeyNames(0)
		sort.Strings(subs)
		for i, s := range subs {
			if depth == 0 || out.Len() > api.MaxDiagnosticOutput {
				fmt.Fprintf(&out, "  subkeys: %s\n", strings.Join(subs[i:], ", "))
				break
			}
			if err := walk(path+`\`+s, depth-1); err != nil {
				fmt.Fprintf(&out, "  %v\n", err)
			}
		}
		return nil
	}
	err = walk(k, 1)
	return out.String(), err
}

func regValue(k registry.Key, name string) string {
	buf := make([]byte, 64<<10)
	n, typ, err := k.GetValue(name, buf)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	b := buf[:min(n, len(buf))]
	switch typ {
	case registry.SZ, registry.EXPAND_SZ:
		s, _, _ := k.GetStringValue(name)
		return fmt.Sprintf("%q", s)
	case registry.MULTI_SZ:
		s, _, _ := k.GetStringsValue(name)
		return fmt.Sprintf("%q", s)
	case registry.DWORD, registry.QWORD:
		v, _, _ := k.GetIntegerValue(name)
		return fmt.Sprintf("%d (0x%x)", v, v)
	}
	if len(b) > 64 {
		return fmt.Sprintf("binary, %d bytes: % x ...", n, b[:64])
	}
	return fmt.Sprintf("binary: % x", b)
}
