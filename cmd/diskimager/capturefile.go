//go:build windows

package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// runCaptureFile is "DiskImager.exe capture-file <path>": a backup of this
// PC's system disk to an image file, with no window. Clean Install uses it
// to put a copy of the PC's original Windows on its USB stick. It prints
// "PHASE <what it is doing>" when that changes (before copying, nothing
// can be counted for minutes), "PROGRESS <done> <total>" lines while
// copying, then "OK <file size>
// <sha256>", or "ERROR <message>" and exits 1.
func runCaptureFile(path string) int {
	if !windows.GetCurrentProcessToken().IsElevated() {
		fmt.Println("ERROR administrator rights are needed")
		return 1
	}
	if !filepath.IsAbs(path) {
		fmt.Println("ERROR the image file must be a full path")
		return 1
	}
	lg := newLogger(path + ".log")
	defer lg.Close()
	prog := &progressState{}
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		said := ""
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				phase, _, done, total, _ := prog.snapshot()
				if phase != said && phase != "" {
					said = phase
					fmt.Printf("PHASE %s\n", phase)
				}
				if total > 0 {
					fmt.Printf("PROGRESS %d %d\n", done, total)
				}
			}
		}
	}()
	res, err := runImage(context.Background(), &destination{Local: path, Name: filepath.Base(path)}, prog, lg)
	close(stop)
	if err != nil {
		lg.Printf("failed: %v", err)
		os.Remove(path)
		fmt.Printf("ERROR %v\n", err)
		return 1
	}
	fmt.Printf("OK %d %s\n", res.FileSize, hex.EncodeToString(res.SHA256))
	return 0
}
