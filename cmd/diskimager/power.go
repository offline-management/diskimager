//go:build windows

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"offline.management/diskimager/internal/winsys"
)

// While a backup runs the PC is to stay on and its Wi-Fi at full power: a
// laptop that sleeps, or a Wi-Fi adapter that dozes, stalls the upload.
// stayAwake asks Windows not to sleep when idle; this also changes the
// active power plan for the backup's duration and puts it back after:
//
//   - sleep and hibernate when idle: never, plugged in and on battery;
//   - closing the lid: nothing, plugged in only (a closed laptop on
//     battery, perhaps in a bag, still sleeps);
//   - the Wi-Fi adapter's power saving: off, plugged in and on battery.
//
// What it was is kept in a file first, so a service that dies during a
// backup puts it back at its next start. A plan lacks a setting on some
// PCs (Modern Standby ones have no sleep timer here): that one is skipped.
// A wired adapter's own energy saving is not touched: changing it restarts
// the adapter, which would cut the backup off.

type powerSetting struct {
	Sub, Setting string
	AC, DC       uint32
	onAC, onDC   int64 // the value during a backup; -1: left as it is
}

type powerSaved struct {
	Scheme   string
	Settings []powerSetting
}

var powerDuringBackup = []powerSetting{
	{Sub: "238c9fa8-0aad-41ed-83f4-97be242c8f20", Setting: "29f6c1db-86da-48c5-9fdb-f2b67b1f44da", onAC: 0, onDC: 0},  // sleep after
	{Sub: "238c9fa8-0aad-41ed-83f4-97be242c8f20", Setting: "9d7815a6-7ee4-497e-8888-515a05f02364", onAC: 0, onDC: 0},  // hibernate after
	{Sub: "4f971e89-eebd-4455-a8de-9e59040e7347", Setting: "5ca83367-6e45-459f-a27b-476b1d01c936", onAC: 0, onDC: -1}, // lid close action
	{Sub: "19cbb8fa-5279-450e-9fac-8a3d5fedd0c1", Setting: "12bbebe6-58d6-4636-95bb-3217ef867c1a", onAC: 0, onDC: 0},  // Wi-Fi power saving: maximum performance
}

var (
	guidRE = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	hexRE  = regexp.MustCompile(`0x[0-9a-fA-F]{8}`)
)

func powerFile() string { return filepath.Join(dataDir(), "power-restore.json") }

func powercfg(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := winsys.HiddenCmd(ctx, winsys.System32("powercfg.exe"), args...).CombinedOutput()
	return string(out), err
}

// powerValues reads a setting's plugged-in and on-battery values from
// powercfg's listing: its last two numbers, in any display language.
func powerValues(out string) (ac, dc uint32, ok bool) {
	m := hexRE.FindAllString(out, -1)
	if len(m) < 2 {
		return 0, 0, false
	}
	a, err1 := strconv.ParseUint(m[len(m)-2][2:], 16, 32)
	d, err2 := strconv.ParseUint(m[len(m)-1][2:], 16, 32)
	return uint32(a), uint32(d), err1 == nil && err2 == nil
}

// powerAlwaysOn changes the active power plan for a backup and returns
// the function that puts it back.
func powerAlwaysOn(logf func(string, ...any)) func() {
	restorePower(logf) // what an earlier backup that died left changed
	out, err := powercfg("/getactivescheme")
	scheme := guidRE.FindString(out)
	if err != nil || scheme == "" {
		logf("power: the active power plan could not be read; it is left as it is")
		return func() {}
	}
	saved := powerSaved{Scheme: scheme}
	for _, p := range powerDuringBackup {
		out, err := powercfg("/query", scheme, p.Sub, p.Setting)
		ac, dc, ok := powerValues(out)
		if err != nil || !ok {
			continue // this PC's plan has no such setting
		}
		p.AC, p.DC = ac, dc
		saved.Settings = append(saved.Settings, p)
	}
	if len(saved.Settings) == 0 {
		return func() {}
	}
	b, _ := json.Marshal(saved)
	if err := os.WriteFile(powerFile(), b, 0o600); err != nil {
		logf("power: not changed, what it was could not be kept: %v", err)
		return func() {}
	}
	n := 0
	for _, p := range saved.Settings {
		if p.onAC >= 0 && uint32(p.onAC) != p.AC {
			powercfg("/setacvalueindex", scheme, p.Sub, p.Setting, fmt.Sprint(p.onAC))
			n++
		}
		if p.onDC >= 0 && uint32(p.onDC) != p.DC {
			powercfg("/setdcvalueindex", scheme, p.Sub, p.Setting, fmt.Sprint(p.onDC))
			n++
		}
	}
	powercfg("/setactive", scheme)
	logf("power: for this backup the PC does not sleep and its Wi-Fi does not save power (%d settings of the power plan changed; put back afterwards)", n)
	return func() { restorePower(logf) }
}

// restorePower puts the power plan back as powerAlwaysOn found it.
func restorePower(logf func(string, ...any)) {
	b, err := os.ReadFile(powerFile())
	if err != nil {
		return
	}
	var saved powerSaved
	if json.Unmarshal(b, &saved) == nil && guidRE.MatchString(saved.Scheme) {
		for _, p := range saved.Settings {
			powercfg("/setacvalueindex", saved.Scheme, p.Sub, p.Setting, fmt.Sprint(p.AC))
			powercfg("/setdcvalueindex", saved.Scheme, p.Sub, p.Setting, fmt.Sprint(p.DC))
		}
		// Applied now only if that plan is still the active one.
		if out, _ := powercfg("/getactivescheme"); guidRE.FindString(out) == saved.Scheme {
			powercfg("/setactive", saved.Scheme)
		}
		logf("power: the power plan is as it was before the backup")
	}
	os.Remove(powerFile())
}
