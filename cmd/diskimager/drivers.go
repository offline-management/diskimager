//go:build windows

package main

import (
	"archive/zip"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"offline.management/diskimager/internal/winsys"

	"offline.management/diskimager/internal/cloud"
	"offline.management/diskimager/internal/inventory"
	"offline.management/diskimager/internal/uploadapi"
)

// Drivers and printers: collection (upload this PC's third-party drivers
// and TCP/IP printers) and deployment (install one from the library).

const maxDriverPackage = 8 << 30

func workDir() string { return filepath.Join(dataDir(), "work") }

func driverStoreINF(published string) (string, error) { return winsys.DriverStoreINF(published) }

type psDevice struct {
	Name, HardwareID, Class, Inf string
}

type psPrinter struct {
	Name, DriverName, PortName, Location, Comment string
	DriverInf                                     string
	Host                                          string
	PortNumber                                    int
	Protocol                                      int // 1 RAW, 2 LPR
	Queue                                         string
	ByteCounting, SNMPEnabled                     bool
	SNMPCommunity                                 string
	SNMPIndex                                     int
	Ticket                                        string // PrintTicket XML: the printer's default preferences
}

const collectScript = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = [Text.Encoding]::UTF8
$devs = @(Get-CimInstance Win32_PnPSignedDriver | Where-Object { $_.InfName -like 'oem*.inf' } | ForEach-Object {
  [pscustomobject]@{ Name = [string]$_.DeviceName; HardwareID = [string]$_.HardWareID; Class = [string]$_.DeviceClass; Inf = [string]$_.InfName } })
$ports = @{}
Get-PrinterPort | Where-Object { $_.CimClass.CimClassName -eq 'MSFT_TcpIpPrinterPort' } | ForEach-Object { $ports[$_.Name] = $_ }
$prns = @(Get-Printer | Where-Object { $_.Type -ne 'Connection' -and $ports.ContainsKey($_.PortName) } | ForEach-Object {
  $port = $ports[$_.PortName]
  $inf = ''
  try { $inf = [string](Get-PrinterDriver -Name $_.DriverName).InfPath } catch {}
  $ticket = ''
  try { $ticket = [string](Get-PrintConfiguration -PrinterName $_.Name).PrintTicketXML } catch {}
  $h = [string]$port.PrinterHostAddress
  if (-not $h) { $h = [string]$port.PrinterHostIP }
  [pscustomobject]@{ Name = [string]$_.Name; DriverName = [string]$_.DriverName; PortName = [string]$_.PortName
    Location = [string]$_.Location; Comment = [string]$_.Comment;
    DriverInf = $inf; Host = $h; PortNumber = [int]$port.PortNumber; Protocol = [int]$port.Protocol
    Queue = [string]$port.LprQueueName; ByteCounting = [bool]$port.LprByteCounting
    SNMPEnabled = [bool]$port.SNMPEnabled; SNMPCommunity = [string]$port.SNMPCommunity; SNMPIndex = [int]$port.SNMPIndex
    Ticket = $ticket } })
Write-Output ('JSON ' + (ConvertTo-Json -Compress -Depth 4 -InputObject @{ Devices = $devs; Printers = $prns }))
`

// collectInventory gathers drivers and printers into a zip and uploads it.
func collectInventory(ctx context.Context, c *cloud.Client, setTask func(string)) (string, error) {
	if err := os.MkdirAll(workDir(), 0o700); err != nil {
		return "", err
	}
	info := deviceInfo()
	m := inventory.Manifest{Computer: info.Computer, OS: info.OS, Arch: runtime.GOARCH, ClientVersion: appVersion, CollectedAt: time.Now().UTC()}
	warn := func(format string, args ...any) { m.Warnings = append(m.Warnings, fmt.Sprintf(format, args...)) }

	setTask("Collecting drivers and printers: listing devices and printers")
	pctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	out, err := runPowerShellEnv(pctx, collectScript, nil)
	cancel()
	if err != nil {
		return "", err
	}
	line := replyLine(out, "JSON ")
	if line == "" {
		return "", fmt.Errorf("no reply from the collection script: %s", strings.TrimSpace(out))
	}
	var got struct {
		Devices  []psDevice
		Printers []psPrinter
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "JSON ")), &got); err != nil {
		return "", fmt.Errorf("reading the collection script's reply: %w", err)
	}

	zpath := filepath.Join(workDir(), fmt.Sprintf("inventory-%d.zip", time.Now().UnixNano()))
	f, err := os.Create(zpath)
	if err != nil {
		return "", err
	}
	defer os.Remove(zpath)
	zw := zip.NewWriter(f)
	fail := func(err error) (string, error) { zw.Close(); f.Close(); return "", err }

	// Driver packages: every oemN.inf, copied from its driver-store folder.
	winDir, _ := windows.GetSystemWindowsDirectory()
	infs, _ := filepath.Glob(filepath.Join(winDir, "INF", "oem*.inf"))
	storeDirs := map[string]string{} // lower driver-store folder -> published name
	for i, inf := range infs {
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		pub := filepath.Base(inf)
		setTask(fmt.Sprintf("Collecting drivers and printers: driver %d of %d", i+1, len(infs)))
		storeINF, err := driverStoreINF(pub)
		if err != nil {
			warn("%s: driver store folder not found: %v", pub, err)
			continue
		}
		dir := filepath.Dir(storeINF)
		zdir := "drivers/" + strings.TrimSuffix(strings.ToLower(pub), ".inf")
		if err := zipDir(zw, dir, zdir); err != nil {
			if ctx.Err() != nil {
				return fail(ctx.Err())
			}
			warn("%s: copying %s: %v", pub, dir, err)
			continue
		}
		storeDirs[strings.ToLower(dir)] = pub
		d := inventory.Driver{PublishedName: pub, Dir: zdir, Inf: filepath.Base(storeINF)}
		for _, dv := range got.Devices {
			if strings.EqualFold(dv.Inf, pub) {
				d.Devices = append(d.Devices, inventory.BoundDevice{Name: dv.Name, HardwareID: dv.HardwareID, Class: dv.Class})
			}
		}
		m.Drivers = append(m.Drivers, d)
	}

	// Printers on Standard TCP/IP ports.
	for i, p := range got.Printers {
		pr := inventory.Printer{Name: p.Name, DriverName: p.DriverName, Location: p.Location, Comment: p.Comment,
			Port: inventory.Port{Name: p.PortName, Host: p.Host, PortNumber: p.PortNumber, Queue: p.Queue,
				LprByteCounting: p.ByteCounting, SNMPEnabled: p.SNMPEnabled, SNMPCommunity: p.SNMPCommunity, SNMPIndex: p.SNMPIndex}}
		switch p.Protocol {
		case 2:
			pr.Port.Protocol = "lpr"
		default:
			pr.Port.Protocol = "raw"
		}
		if p.DriverInf != "" {
			pr.DriverPackage = storeDirs[strings.ToLower(filepath.Dir(p.DriverInf))]
		}
		if err := pr.Validate(); err != nil {
			warn("%v", err)
			continue
		}
		setTask(fmt.Sprintf("Collecting drivers and printers: printer %d of %d", i+1, len(got.Printers)))
		if p.Ticket == "" {
			warn("printer %s: Windows returned no preferences (print ticket)", p.Name)
		} else {
			name := fmt.Sprintf("printers/%d.xml", i)
			w, err := zw.Create(name)
			if err == nil {
				_, err = w.Write([]byte(p.Ticket))
			}
			if err != nil {
				return fail(err)
			}
			pr.Settings = name
		}
		m.Printers = append(m.Printers, pr)
	}

	js, _ := json.MarshalIndent(m, "", "  ")
	w, err := zw.Create(inventory.ManifestName)
	if err == nil {
		_, err = w.Write(js)
	}
	if err == nil {
		err = zw.Close()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	st, _ := os.Stat(zpath)
	setTask(fmt.Sprintf("Collecting drivers and printers: uploading %d MB", st.Size()>>20))
	if err := c.UploadInventory(ctx, zpath); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d drivers, %d TCP/IP printers, %d MB, %d warnings", len(m.Drivers), len(m.Printers), st.Size()>>20, len(m.Warnings)), nil
}

func zipDir(zw *zip.Writer, dir, prefix string) error { return winsys.ZipDir(zw, dir, prefix) }

// ---- deployment ----

func deployAssignment(ctx context.Context, c *cloud.Client, a uploadapi.Assignment, setTask func(string)) (string, error) {
	if a.Driver == nil && a.Printer == nil {
		return "", errors.New("the assignment has nothing to install")
	}
	if err := os.MkdirAll(workDir(), 0o700); err != nil {
		return "", err
	}
	work, err := os.MkdirTemp(workDir(), "deploy-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	var report []string
	if a.Driver != nil {
		setTask("Installing " + a.Driver.Name + ": downloading")
		msg, err := installDriver(ctx, c, a.Driver, work)
		report = append(report, msg)
		if err != nil {
			return strings.Join(report, "\n"), err
		}
	}
	if a.Printer != nil {
		setTask("Installing printer " + a.Printer.Name)
		msg, err := installPrinter(ctx, c, a, work)
		report = append(report, msg)
		if err != nil {
			return strings.Join(report, "\n"), err
		}
	}
	return strings.TrimSpace(strings.Join(report, "\n")), nil
}

func installDriver(ctx context.Context, c *cloud.Client, d *uploadapi.DriverDownload, work string) (string, error) {
	zpath := filepath.Join(work, "package.zip")
	if err := c.DownloadFile(ctx, d.URL, zpath, d.Size, d.SHA256); err != nil {
		return "", fmt.Errorf("downloading the driver: %w", err)
	}
	dir := filepath.Join(work, "pkg")
	if _, err := inventory.Extract(zpath, dir, maxDriverPackage); err != nil {
		return "", fmt.Errorf("unpacking the driver: %w", err)
	}
	inf := filepath.Join(dir, filepath.Base(d.Inf))
	if d.Inf == "" || !fileExists(inf) {
		return "", fmt.Errorf("the package has no %s", d.Inf)
	}
	winDir, _ := windows.GetSystemWindowsDirectory()
	pctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	out, err := hiddenCmd(pctx, filepath.Join(winDir, "System32", "pnputil.exe"), "/add-driver", inf, "/install").CombinedOutput()
	text := tail(strings.TrimSpace(string(out)), 1500)
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		return text, err
	}
	switch code {
	case 0:
		return "Driver " + d.Name + " installed.\n" + text, nil
	case 3010:
		return "Driver " + d.Name + " installed; Windows needs a restart to finish.\n" + text, nil
	case 259: // ERROR_NO_MORE_ITEMS: added to the driver store, no device needed it
		return "Driver " + d.Name + " added to the driver store (no device on this PC uses it yet).\n" + text, nil
	}
	return text, fmt.Errorf("pnputil failed with exit code %d", code)
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

const printerScript = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = [Text.Encoding]::UTF8
$name = $env:OM_NAME; $drv = $env:OM_DRIVER; $port = $env:OM_PORT
if (-not (Get-PrinterDriver -Name $drv -ErrorAction SilentlyContinue)) {
  try { Add-PrinterDriver -Name $drv } catch { Write-Output ('ERR the printer driver "' + $drv + '" is not on this PC and could not be added: ' + $_.Exception.Message); exit 0 }
  Write-Output ('NOTE added printer driver ' + $drv)
}
$existing = Get-PrinterPort -Name $port -ErrorAction SilentlyContinue
if ($existing) {
  $h = [string]$existing.PrinterHostAddress
  if ($existing.CimClass.CimClassName -ne 'MSFT_TcpIpPrinterPort' -or ($h -and $h -ne $env:OM_HOST)) {
    $port = $port + '_om'
    $existing = Get-PrinterPort -Name $port -ErrorAction SilentlyContinue
  }
}
if (-not $existing) {
  if ($env:OM_PROTO -eq 'lpr') {
    Add-PrinterPort -Name $port -LprHostAddress $env:OM_HOST -LprQueueName $env:OM_QUEUE -LprByteCounting:($env:OM_BYTES -eq '1')
  } elseif ($env:OM_SNMP -eq '1') {
    Add-PrinterPort -Name $port -PrinterHostAddress $env:OM_HOST -PortNumber ([int]$env:OM_PORTNUM) -SNMP ([int]$env:OM_SNMPINDEX) -SNMPCommunity $env:OM_COMMUNITY
  } else {
    Add-PrinterPort -Name $port -PrinterHostAddress $env:OM_HOST -PortNumber ([int]$env:OM_PORTNUM)
  }
  Write-Output ('NOTE added port ' + $port)
}
if (Get-Printer -Name $name -ErrorAction SilentlyContinue) {
  Set-Printer -Name $name -DriverName $drv -PortName $port
  Write-Output ('NOTE updated the existing printer ' + $name)
} else {
  Add-Printer -Name $name -DriverName $drv -PortName $port
  Write-Output ('NOTE added printer ' + $name)
}
if ($env:OM_LOCATION) { Set-Printer -Name $name -Location $env:OM_LOCATION }
if ($env:OM_COMMENT) { Set-Printer -Name $name -Comment $env:OM_COMMENT }
Write-Output 'OK'
`

const ticketScript = `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
Set-PrintConfiguration -PrinterName $env:OM_NAME -PrintTicketXml (Get-Content -LiteralPath $env:OM_TICKET -Raw -Encoding UTF8)
Write-Output 'OK'
`

func installPrinter(ctx context.Context, c *cloud.Client, a uploadapi.Assignment, work string) (string, error) {
	p := a.Printer
	if err := p.Validate(); err != nil {
		return "", err
	}
	b := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	env := []string{
		"OM_NAME=" + p.Name, "OM_DRIVER=" + p.DriverName, "OM_PORT=" + cmp.Or(p.Port.Name, "IP_"+p.Port.Host),
		"OM_HOST=" + p.Port.Host, "OM_PORTNUM=" + fmt.Sprint(p.Port.PortNumber), "OM_PROTO=" + p.Port.Protocol,
		"OM_QUEUE=" + p.Port.Queue, "OM_BYTES=" + b(p.Port.LprByteCounting),
		"OM_SNMP=" + b(p.Port.SNMPEnabled && p.Port.SNMPCommunity != ""), "OM_SNMPINDEX=" + fmt.Sprint(max(p.Port.SNMPIndex, 1)),
		"OM_COMMUNITY=" + p.Port.SNMPCommunity, "OM_LOCATION=" + p.Location, "OM_COMMENT=" + p.Comment,
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	out, err := runPowerShellEnv(pctx, printerScript, env)
	cancel()
	var notes []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "NOTE ") {
			notes = append(notes, strings.TrimPrefix(l, "NOTE "))
		}
	}
	report := strings.Join(notes, "; ")
	if err != nil {
		return report, err
	}
	if e := replyLine(out, "ERR "); e != "" {
		return report, errors.New(strings.TrimPrefix(e, "ERR "))
	}
	if replyLine(out, "OK") == "" {
		return report, fmt.Errorf("the printer script did not finish: %s", tail(strings.TrimSpace(out), 500))
	}
	if a.SettingsURL != "" {
		sp := filepath.Join(work, "ticket.xml")
		err := c.DownloadFile(ctx, a.SettingsURL, sp, 0, "")
		if err == nil {
			pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			var out string
			out, err = runPowerShellEnv(pctx, ticketScript, []string{"OM_NAME=" + p.Name, "OM_TICKET=" + sp})
			cancel()
			if err == nil && replyLine(out, "OK") == "" {
				err = errors.New(tail(strings.TrimSpace(out), 300))
			}
		}
		if err != nil {
			report += "; saved preferences not applied: " + err.Error()
		} else {
			report += "; preferences restored"
		}
	}
	return "Printer " + p.Name + " installed (" + p.Port.Address() + "): " + report, nil
}
