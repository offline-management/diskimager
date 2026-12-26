//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"offline.management/diskimager/internal/cloud"
	"offline.management/diskimager/internal/dimg"
	"offline.management/diskimager/internal/lineage"
	"offline.management/diskimager/internal/remote"
	"offline.management/diskimager/internal/uploadapi"
)

// destination is where the image goes: a local file, a dimgserver, or the
// offline.management portal.
type destination struct {
	Local  string         // file path, when saving locally
	Remote *remote.Target // server, when uploading
	Cloud  *cloud.Client  // portal, when the destination is left empty
	Name   string         // file name (remote: name requested from the server)

	sink      *remote.ImageSink
	slot      *cloud.Upload
	stopWatch context.CancelFunc

	// Service mode: no browser, and the agent tracks the account itself.
	quiet  bool
	onSlot func(*cloud.Upload)

	// Incrementals (service mode): the last verified image, if one may be
	// built on, and what the portal agreed to.
	last *lineage.Last
	full bool
	// gold: a gold-source capture, with the PC's setup and join state.
	gold          bool
	setup, joined string
	plan          lineage.Plan
}

var unsafeNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func defaultImageName() string {
	host, _ := os.Hostname()
	host = strings.Trim(unsafeNameChars.ReplaceAllString(host, "-"), "-.")
	if host == "" {
		host = "pc"
	}
	return fmt.Sprintf("%s-%s.dimg", host, time.Now().Format("2006-01-02"))
}

func parseDestination(s string) (*destination, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		if cloudURL == "" {
			return nil, errors.New("choose where to save the image, or paste an upload URL from dimgserver")
		}
		c, err := cloud.New(cloudURL, cloudPin)
		if err != nil {
			return nil, err
		}
		return &destination{Cloud: c, Name: defaultImageName()}, nil
	}
	if remote.IsURL(s) {
		t, err := remote.ParseTarget(s)
		if err != nil {
			return nil, err
		}
		return &destination{Remote: t, Name: defaultImageName()}, nil
	}
	if !filepath.IsAbs(s) {
		return nil, fmt.Errorf("%q is not a full file path. Use Browse… to choose a file, or paste an upload URL", s)
	}
	return &destination{Local: s, Name: filepath.Base(s)}, nil
}

// isLocal reports whether the image is saved to a file on this PC.
func (d *destination) isLocal() bool { return d.Remote == nil && d.Cloud == nil }

func (d *destination) String() string {
	if d.Cloud != nil {
		return "upload to " + d.Cloud.Base
	}
	if d.Remote != nil {
		return fmt.Sprintf("server %s, as %s", d.Remote.Host(), d.Name)
	}
	return d.Local
}

// logPath is where the run's log is written locally.
func (d *destination) logPath() string {
	if d.isLocal() {
		return logPathFor(d.Local)
	}
	name := strings.TrimSuffix(d.Name, filepath.Ext(d.Name)) + ".log"
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		if f, err := os.CreateTemp(dir, ".write-test-*"); err == nil {
			f.Close()
			os.Remove(f.Name())
			return filepath.Join(dir, name)
		}
	}
	return filepath.Join(os.TempDir(), name)
}

// preflight checks the destination before any snapshot is taken.
func (d *destination) preflight(ctx context.Context, disk *diskInfo, osi osMeta, prog *progressState, lg *logger) error {
	if d.Cloud != nil {
		return d.createSlot(ctx, disk, osi, prog, lg)
	}
	if d.Remote == nil {
		if err := checkTarget(d.Local, disk); err != nil {
			return err
		}
		if free, err := freeSpace(filepath.Dir(d.Local)); err == nil {
			lg.Printf("free space at target: %s", humanBytes(free))
		}
		return nil
	}
	pi, err := d.Remote.Ping(ctx)
	if err != nil {
		return err
	}
	lg.Printf("server %s: dimgserver %s on %q, %s free", d.Remote.Host(), pi.Version, pi.Server, humanBytes(pi.FreeBytes))
	if pi.FreeBytes >= 0 && pi.FreeBytes < 2<<30 {
		return fmt.Errorf("the server has only %s free", humanBytes(pi.FreeBytes))
	}
	return nil
}

func (d *destination) open(ctx context.Context, plannedBytes int64, prog *progressState, lg *logger) (dimg.Sink, error) {
	if d.Cloud != nil {
		s, where, err := d.Cloud.Begin(ctx, d.slot, plannedBytes, cloud.Events{
			WaitingForClaim: func(on bool) {
				prog.setWaitingClaim(on)
				if on {
					lg.Printf("upload paused: unclaimed images are limited to %s; waiting for code %s to be claimed",
						humanBytes(d.slot.AnonymousLimitBytes), d.slot.CodeDisplay)
				} else {
					lg.Printf("upload resumed")
				}
			},
			Retry: func(part int, err error) { lg.Printf("retrying part %d: %v", part, err) },
			Offline: func(on bool, err error) {
				prog.setWaitingNet(on)
				if on {
					lg.Printf("upload paused, waiting for the network: %v", err)
				} else {
					lg.Printf("network is back; upload continues")
				}
			},
		})
		if err != nil {
			return nil, err
		}
		lg.Printf("uploading to %s", where)
		return s, nil
	}
	if d.Remote == nil {
		return dimg.NewFileSink(d.Local)
	}
	s, err := d.Remote.NewImageSink(ctx, d.Name, plannedBytes)
	if err != nil {
		return nil, err
	}
	d.sink = s
	return s, nil
}

// storedAs describes where the finished image ended up.
func (d *destination) storedAs() string {
	if d.Cloud != nil {
		return fmt.Sprintf("offline.management (code %s)", d.slot.CodeDisplay)
	}
	if d.Remote == nil {
		return d.Local
	}
	name := d.Name
	if d.sink != nil && d.sink.Result() != nil {
		name = d.sink.Result().Name
	}
	return fmt.Sprintf("%s on %s", name, d.Remote.Host())
}

// uploadLog sends the run's log to the server, best effort.
func (d *destination) uploadLog(path string) error {
	if d.Remote == nil && d.slot == nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if d.slot != nil {
		return d.Cloud.UploadLog(ctx, d.slot, data)
	}
	return d.Remote.UploadLog(ctx, filepath.Base(path), data)
}

// createSlot gets a claim code from the portal, shows it, opens the claim
// page and starts watching for the code to be claimed. It runs after the PC
// has been checked and before any snapshot or upload.
func (d *destination) createSlot(ctx context.Context, disk *diskInfo, osi osMeta, prog *progressState, lg *logger) error {
	host, _ := os.Hostname()
	req := uploadapi.CreateRequest{
		Computer:      host,
		OS:            strings.TrimSpace(fmt.Sprintf("%s %s (build %d.%d)", osi.ProductName, osi.DisplayVersion, osi.Build, osi.UBR)),
		Disk:          fmt.Sprintf("%s, %s", disk.Model, humanBytes(disk.Size)),
		ClientVersion: appVersion,
	}
	lineage.Request(&req, d.last, d.full)
	req.SharedBase = !d.gold
	if d.gold {
		req.Gold, req.Setup, req.Joined, req.Hardware = true, d.setup, d.joined, smbiosSystem().Hardware()
		req.Parent, req.ParentSHA256 = "", ""
	}
	u, err := d.Cloud.Create(ctx, req)
	if err != nil {
		return err
	}
	d.plan = lineage.Decide(u, d.last)
	if u.SharedBase != nil && d.plan.Prev == nil && !d.gold {
		// The organization's base image: this backup stores only what
		// it does not hold. Without its index the backup is stored whole.
		if x, err := d.sharedIndex(ctx, u); err != nil {
			lg.Printf("the index of the organization's base image %s could not be had (%v); this backup is stored whole", u.SharedBase.ID, err)
		} else {
			d.plan.Base = x
			d.plan.Lineage.Base = &dimg.Parent{ID: u.SharedBase.ID, SHA256: u.SharedBase.SHA256}
			lg.Printf("stored against the organization's base image %s (%d blocks, %s): only what it does not hold is uploaded",
				u.SharedBase.ID, x.Blocks(), humanBytes(int64(x.Blocks())*dimg.BaseBlock))
		}
	}
	switch {
	case d.plan.Prev != nil:
		lg.Printf("incremental #%d on upload %s", u.ChainLength, u.Parent)
	case d.full:
		lg.Printf("full image (asked for)")
	case u.FullReason != "":
		lg.Printf("full image: %s", u.FullReason)
	case d.last == nil && d.quiet:
		lg.Printf("full image (no earlier image to build on)")
	}
	d.slot = u
	if d.onSlot != nil {
		d.onSlot(u)
	}
	if d.quiet {
		if u.ExpiresAt.IsZero() {
			lg.Printf("upload %s belongs to the PC's account", u.ID)
		} else {
			lg.Printf("upload %s: the PC is not claimed, so the image is limited to %s and deleted after %s unless the PC is claimed",
				u.ID, humanBytes(u.AnonymousLimitBytes), time.Until(u.ExpiresAt).Round(time.Hour))
		}
		return nil
	}
	lg.Printf("claim code %s (%s); unclaimed images are limited to %s and deleted after %s",
		u.CodeDisplay, u.ClaimURL, humanBytes(u.AnonymousLimitBytes), time.Until(u.ExpiresAt).Round(time.Hour))
	prog.setClaim(u.CodeDisplay, u.ClaimURL)
	openBrowser(u.ClaimURL)

	wctx, cancel := context.WithCancel(context.Background())
	d.stopWatch = cancel
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			if st, err := d.Cloud.Status(wctx, u); err == nil && st.Claimed {
				prog.setClaimedBy(st.ClaimedBy)
				lg.Printf("code %s claimed by %s", u.CodeDisplay, st.ClaimedBy)
				return
			}
			select {
			case <-wctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return nil
}

// finishCloud stops watching for the claim and, if the run failed, tells
// the portal to discard the upload.
func (d *destination) finishCloud(failed bool) {
	if d.stopWatch != nil {
		d.stopWatch()
	}
	if failed && d.slot != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		d.Cloud.Abort(ctx, d.slot)
	}
}

// openBrowser opens url in the user's browser. Going through explorer.exe
// starts the browser unelevated even though DiskImager runs as admin.
func openBrowser(url string) {
	windows.ShellExecute(0, u16("open"), u16("explorer.exe"), u16(`"`+url+`"`), nil, windows.SW_SHOWNORMAL)
}

// The last destination is remembered so the upload URL need not be pasted
// again on the next run.
const settingsKey = `Software\DiskImager`

func loadLastDestination() string {
	k, err := registry.OpenKey(registry.CURRENT_USER, settingsKey, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, _, _ := k.GetStringValue("LastDestination")
	return v
}

func saveLastDestination(s string) {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, settingsKey, registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	k.SetStringValue("LastDestination", s)
}

// sharedIndex loads the index of the base image the portal offered, from
// this PC's copy if it has one, else from the portal.
func (d *destination) sharedIndex(ctx context.Context, u *cloud.Upload) (*dimg.BaseIndex, error) {
	path := filepath.Join(dataDir(), "base-"+u.SharedBase.ID+".dbx")
	if st, err := os.Stat(path); err != nil || st.Size() != u.SharedBase.IndexSize {
		old, _ := filepath.Glob(filepath.Join(dataDir(), "base-*.dbx*")) // another base's, or a damaged copy
		for _, f := range old {
			os.Remove(f)
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		defer cancel()
		if err := d.Cloud.SharedIndex(ctx, u, path); err != nil {
			return nil, err
		}
	}
	x, err := dimg.LoadBaseIndex(path)
	if err != nil {
		os.Remove(path)
	}
	return x, err
}
