//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
	"offline.management/diskimager/internal/winsys"

	"offline.management/diskimager/internal/agent"
	"offline.management/diskimager/internal/cloud"
	"offline.management/diskimager/internal/goldsrc"
	"offline.management/diskimager/internal/lineage"
	"offline.management/diskimager/internal/release"
	"offline.management/diskimager/internal/uploadapi"
)

// rotatingLog is the service's own log, kept under 5 MB.
type rotatingLog = winsys.Log

type winService struct{}

func runService() {
	svc.Run(serviceName, winService{})
}

func (winService) Execute(args []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	secureDataDir()
	removeOldCopies()
	// Leftovers of earlier upgrades (files still in use stay until next time).
	old, _ := filepath.Glob(filepath.Join(updateDir(), "*.exe"))
	for _, f := range old {
		os.Remove(f)
	}
	lg := &rotatingLog{Path: filepath.Join(dataDir(), "logs", "service.log")}
	lg.Printf("%s %s service starting", appName, appVersion)
	restorePower(lg.Printf) // a backup that died with the power plan changed

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, err := newAgent(lg, cancel) // calls fitToHardware on new hardware
	if err != nil {
		lg.Printf("cannot start: %v", err)
		return false, 1
	}
	resumeFit(lg.Printf)
	resumeRename(lg.Printf, a) // before the first report, so the portal sees the new name pending
	done := make(chan struct{})
	go cleanTravelBoot(lg.Printf) // left by a procedure that stopped, or just used
	go servePipe(ctx, a, lg.Printf)
	go func() {
		a.Run(ctx)
		close(done)
	}()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case <-done: // uninstalled (removeSelf): Windows deletes the service now
			lg.Printf("stopping: uninstalled")
			return false, 0
		case c, ok := <-req:
			if !ok {
				return false, 0
			}
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				lg.Printf("stopping")
				status <- svc.Status{State: svc.StopPending, WaitHint: 30000}
				cancel()
				select {
				case <-done:
				case <-time.After(25 * time.Second):
					lg.Printf("backup did not stop in time")
				}
				return false, 0
			}
		}
	}
}

func newAgent(lg *rotatingLog, stop func()) (*agent.Agent, error) {
	if cloudURL == "" {
		return nil, fmt.Errorf("no offline.management address built in")
	}
	c, err := cloud.New(cloudURL, cloudPin)
	if err != nil {
		return nil, err
	}
	cfg := agent.Config{
		Client:      c,
		StatePath:   statePath(),
		Info:        deviceInfo,
		Backup:      serviceBackup,
		Logf:        lg.Printf,
		Version:     appVersion,
		Arch:        runtime.GOARCH,
		UpdateDir:   updateDir(),
		Hardware:    hardwareIDs,
		Moved:       func(newMachine bool) { fitToHardware(lg.Printf, newMachine) },
		Collect:     collectInventory,
		Deploy:      deployAssignment,
		Diagnose:    diagnose,
		Restart:     func(arg string) error { return restartComputer(serviceAgent, arg, lg.Printf) },
		USB:         agentUSB,
		FindMissing: findMissing,
	}
	if releaseKey != "" {
		key, err := release.ParsePublicKey(releaseKey)
		if err != nil {
			return nil, err
		}
		cfg.ReleaseKey, cfg.ApplyUpgrade = key, applyUpgrade
	} else {
		lg.Printf("no release key built in: automatic upgrades are off")
	}
	cfg.WriteUSB = func(id string) error { return startUSBWrite(id, "a technician, from the website", lg.Printf) }
	cfg.Uninstall = func() error { return removeSelf(lg.Printf, stop) }
	a, err := agent.New(cfg)
	serviceAgent = a
	return a, err
}

// serviceAgent is the service's agent, for what the website asks of it
// after it was made (a reload's backup).
var serviceAgent *agent.Agent

func deviceInfo() uploadapi.DeviceInfo {
	host, _ := os.Hostname()
	osi := readOSInfo()
	info := uploadapi.DeviceInfo{
		Computer:      host,
		OS:            strings.TrimSpace(fmt.Sprintf("%s %s (build %d.%d)", osi.ProductName, osi.DisplayVersion, osi.Build, osi.UBR)),
		ClientVersion: appVersion,
		Arch:          runtime.GOARCH,
		PendingName:   pendingComputerName(),
		Hardware:      smbiosSystem().Hardware(),
		MachineUUID:   smbiosSystem().UUID,
		Serial:        smbiosSystem().Serial,
	}
	info.Setup, info.Joined = setupState()
	if _, disk, err := systemDisk(); err == nil {
		info.Disk = fmt.Sprintf("%s, %s", disk.Model, humanBytes(disk.Size))
	}
	return info
}

// stayAwake keeps the PC from sleeping until the returned function is
// called. The request belongs to a thread, so it gets one of its own.
func stayAwake() func() {
	stop := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		keepAwake(true)
		<-stop
		keepAwake(false)
	}()
	return func() { close(stop) }
}

// serviceBackup takes one image and uploads it to the portal.
func serviceBackup(ctx context.Context, j *agent.Job) (int64, error) {
	prog := &progressState{}
	j.SetSource(func() agent.Progress {
		phase, busy, done, total, _ := prog.snapshot()
		_, _, _, waiting := prog.claim()
		if prog.netWaiting() {
			phase, busy = "Waiting for the network (the backup continues when it returns)", true
		}
		return agent.Progress{Phase: phase, Busy: busy, Done: done, Total: total, WaitingClaim: waiting}
	})
	pruneLogs(30 * 24 * time.Hour)
	store := lineage.Store{Dir: dataDir()}
	dest := &destination{Cloud: j.Client, Name: defaultImageName(), quiet: true,
		onSlot: func(u *cloud.Upload) { j.SetUpload(u.ID) }, full: j.Full, gold: j.Gold}
	if !j.Full {
		dest.last = store.Load()
	}
	if j.Gold {
		// Checked again here: the portal's view may be out of date.
		setup, joined := setupState()
		if why := goldsrc.Why(setup, joined); why != "" {
			return 0, fmt.Errorf("this PC cannot be captured as a gold source: %s", why)
		}
		dest.setup, dest.joined = setup, joined
	}
	logPath := filepath.Join(dataDir(), "logs",
		strings.TrimSuffix(dest.Name, ".dimg")+time.Now().Format("-150405")+".log")
	lg := newLogger(logPath)
	if j.Gold {
		lg.Printf("gold-source capture started (%s); setup state %s, joined to %s", j.Origin, dest.setup, dest.joined)
	} else {
		lg.Printf("backup started (%s)", j.Origin)
	}
	defer stayAwake()()
	defer powerAlwaysOn(lg.Printf)()

	res, err := runImage(ctx, dest, prog, lg)
	if err != nil {
		lg.Printf("FAILED: %v", err)
	} else if j.Gold {
		// Later backups do not build on a gold source; the record of the
		// last backup stays as it was.
		lg.Printf("gold source captured as upload %s", dest.slot.ID)
	} else if serr := store.Save(dest.slot.ID, res.SHA256, res.Manifest); serr != nil {
		// The image is fine; the next backup will just be a full one.
		lg.Printf("could not record this image for the next incremental: %v", serr)
	}
	dest.finishCloud(err != nil)
	if uerr := dest.uploadLog(logPath); uerr != nil {
		lg.Printf("could not send the log: %v", uerr)
	}
	lg.Close()
	if err != nil {
		return 0, err
	}
	return res.FileSize, nil
}

// pruneLogs deletes backup logs older than age (they are also uploaded
// with each image).
func pruneLogs(age time.Duration) {
	logs, _ := filepath.Glob(filepath.Join(dataDir(), "logs", "*.log"))
	for _, f := range logs {
		if strings.HasPrefix(filepath.Base(f), "service.log") {
			continue
		}
		if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) > age {
			os.Remove(f)
		}
	}
}
