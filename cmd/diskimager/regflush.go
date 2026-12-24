//go:build windows

package main

import (
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Windows writes registry changes to disk lazily. A snapshot taken soon
// after a change (DiskImager's own install, right before the first
// backup, for one) could then hold the files without the registry entries
// that go with them: a restored PC lacked the DiskImager service although
// its program files were there. flushRegistry writes every loaded hive to
// disk first.

var procRegFlushKey = windows.NewLazySystemDLL("advapi32.dll").NewProc("RegFlushKey")

func regFlush(root registry.Key, path string) error {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if r, _, _ := procRegFlushKey.Call(uintptr(k)); r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

// flushRegistry writes the machine hives and every loaded user hive to
// disk. Failures are logged, not fatal.
func flushRegistry(logf func(string, ...any)) {
	n := 0
	for _, h := range []string{"SYSTEM", "SOFTWARE", "SAM", "SECURITY", "BCD00000000"} {
		if err := regFlush(registry.LOCAL_MACHINE, h); err != nil {
			if h != "BCD00000000" { // absent on some systems
				logf("flushing the registry (HKLM\\%s): %v", h, err)
			}
			continue
		}
		n++
	}
	if k, err := registry.OpenKey(registry.USERS, "", registry.ENUMERATE_SUB_KEYS); err == nil {
		names, _ := k.ReadSubKeyNames(-1)
		k.Close()
		for _, u := range names {
			if regFlush(registry.USERS, u) == nil {
				n++
			}
		}
	}
	logf("registry written to disk (%d hives)", n)
}
