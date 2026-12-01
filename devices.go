package main

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Device struct {
	Name      string `json:"name"`      // mpv/pulseaudio sink name (or synthesized for unconnected BT)
	Label     string `json:"label"`     // human readable name
	Type      string `json:"type"`      // "system" | "bluetooth"
	MAC       string `json:"mac"`       // bluetooth MAC when known
	Connected bool   `json:"connected"` // bluetooth: audio sink currently exists
	Paired    bool   `json:"paired"`    // bluetooth: already paired (false = discovered by scan, needs pairing)
}

var (
	scanMu sync.Mutex // only one bluetooth discovery at a time

	// cache of devices discovered by the latest bluetooth scan.
	// Needed because some bluez versions do not immediately list
	// freshly discovered (unknown) devices in `bluetoothctl devices`.
	lastScanMu   sync.Mutex
	lastScan     map[string]string // mac -> name
	lastScanTime time.Time
	// cached pactl major version (-1 = unknown, detected once)
	//pactlVerOnce sync.Once
	//pactlVer     int
)

const lastScanTTL = 10 * time.Minute

func runCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

/* ---------------- pactl version & sink listing ---------------- */

// pactlMajorVersion returns the major version of pactl
// (e.g. 13 for "pactl 13.99.0", 15 for "pactl 15.0").
// Returns -1 if pactl is missing or the version cannot be parsed.

/*func pactlMajorVersion() int {
	out, err := runCmd(5*time.Second, "pactl", "--version")
	if err != nil {
		return -1
	}
	// typical output: "pactl 13.99.0"
	f := strings.Fields(out)
	if len(f) < 2 {
		return -1
	}
	majorStr := strings.SplitN(f[len(f)-1], ".", 2)[0]
	major, err := strconv.Atoi(majorStr)
	if err != nil {
		return -1
	}
	return major
}

func pactlVersionCached() int {
	pactlVerOnce.Do(func() {
		pactlVer = pactlMajorVersion()
		if pactlVer >= 0 {
			log.Printf("detected pactl version major: %d", pactlVer)
		} else {
			log.Printf("pactl version unknown or pactl not installed")
		}
	})
	return pactlVer
}*/

// sinkInfo is a minimal, version-independent sink representation.
type sinkInfo struct {
	Name        string
	Description string
}

/*type pactlSink struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}*/

// listSinks returns all audio output sinks.
// pactl >= 15.0: JSON output ("pactl -f json list sinks").
// pactl <  15.0 (e.g. 13.99 on Ubuntu 20.04): plain text output
// ("pactl list sinks") parsed line by line.
func listSinks() []sinkInfo {
	/*ver := pactlVersionCached()
	// JSON is supported starting from pactl 15.0; also try it when version is unknown.
	if ver >= 15 || ver == -1 {
		if out, err := runCmd(5*time.Second, "pactl", "-f", "json", "list", "sinks"); err == nil && out != "" { //strings.HasPrefix(out, "[")
			var sinks []pactlSink
			outLen := len(out)
			for i := 0; i < outLen; i++ {
				if out[i] == '[' || out[i] == '{' {
					out = out[i:]
					break
				}
			}
			if json.Unmarshal([]byte(out), &sinks) == nil {
				res := make([]sinkInfo, 0, len(sinks))
				for _, s := range sinks {
					if s.Name != "" {
						res = append(res, sinkInfo{Name: s.Name, Description: s.Description})
					}
				}
				return res
			}
		}
	}*/
	// Fallback for old pactl (< 15.0) or failed JSON: parse text output.
	out, err := runCmd(5*time.Second, "pactl", "list", "sinks")
	if err == nil {
		log.Printf("parseSinksText")
		return parseSinksText(out)
	}
	return nil
}

// parseSinksText parses the classic text output of "pactl list sinks":
//
//	Sink #0
//	        State: SUSPENDED
//	        Name: auto_null
//	        Description: Dummy Output
//	        ...
func parseSinksText(out string) []sinkInfo {
	var res []sinkInfo
	var cur *sinkInfo
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "Sink #") {
			if cur != nil && cur.Name != "" {
				res = append(res, *cur)
			}
			cur = &sinkInfo{}
			continue
		}
		if cur == nil {
			// some pactl builds don't print "Sink #" headers — start on first "Name:"
			if strings.HasPrefix(t, "Name: ") {
				cur = &sinkInfo{}
			} else {
				continue
			}
		}
		if strings.HasPrefix(t, "Name: ") {
			if cur.Name != "" {
				// next sink started without a "Sink #" header
				res = append(res, *cur)
				cur = &sinkInfo{}
			}
			cur.Name = strings.TrimSpace(strings.TrimPrefix(t, "Name: "))
			log.Printf("%s", "sink name "+cur.Name)
		} else if strings.HasPrefix(t, "Description: ") {
			cur.Description = strings.TrimSpace(strings.TrimPrefix(t, "Description: "))
		}
	}
	if cur != nil && cur.Name != "" {
		res = append(res, *cur)
	}
	return res
}

// parseBTDeviceLines parses bluetoothctl output lines like:
//
//	Device AA:BB:CC:DD:EE:FF Some Name          (from `bluetoothctl devices`)
//	[NEW] Device AA:BB:CC:DD:EE:FF Some Name    (from live discovery output)
//
// and returns mac -> name. Lines like "[CHG] Device ... RSSI: -60" are ignored.
func parseBTDeviceLines(out string) map[string]string {
	res := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[NEW] Device ") {
			line = strings.TrimPrefix(line, "[NEW] ")
		}
		if !strings.HasPrefix(line, "Device ") {
			continue
		}
		rest := strings.TrimPrefix(line, "Device ")
		sp := strings.SplitN(rest, " ", 2)
		if len(sp) < 2 {
			continue
		}
		mac := sp[0]
		if len(mac) != 17 || strings.Count(mac, ":") != 5 {
			continue
		}
		name := strings.TrimSpace(sp[1])
		if name == "" {
			continue
		}
		res[mac] = name
	}
	return res
}

// storeScanResults remembers devices discovered during a scan.
func storeScanResults(found map[string]string) {
	if len(found) == 0 {
		return
	}
	lastScanMu.Lock()
	defer lastScanMu.Unlock()
	if lastScan == nil {
		lastScan = map[string]string{}
	}
	for mac, name := range found {
		lastScan[mac] = name
	}
	lastScanTime = time.Now()
}

// recentScanResults returns the cached discovery results (if not older than TTL).
func recentScanResults() map[string]string {
	lastScanMu.Lock()
	defer lastScanMu.Unlock()
	out := map[string]string{}
	if lastScanTime.IsZero() || time.Since(lastScanTime) > lastScanTTL {
		return out
	}
	for k, v := range lastScan {
		out[k] = v
	}
	return out
}

// pairedBluetoothMacs returns the set of currently paired MAC addresses.
func pairedBluetoothMacs() map[string]bool {
	paired := map[string]bool{}
	if out, err := runCmd(5*time.Second, "bluetoothctl", "devices", "Paired"); err == nil {
		for mac := range parseBTDeviceLines(out) {
			paired[mac] = true
		}
	}
	if len(paired) == 0 {
		// older bluez versions use "paired-devices"
		if out, err := runCmd(5*time.Second, "bluetoothctl", "paired-devices"); err == nil {
			for mac := range parseBTDeviceLines(out) {
				paired[mac] = true
			}
		}
	}
	return paired
}

// detectDevices scans audio outputs (pactl sinks) and bluetooth audio devices:
// paired/known ones AND unknown ones discovered by the latest scan
// (scanBluetooth fills the lastScan cache; rescanDevices(scanSeconds>0)
// runs discovery automatically before detection).
func detectDevices() []Device {
	devs := []Device{}           //{Name: "auto", Label: "System default", Type: "system", Connected: true, Paired: true}
	btSinks := map[string]bool{} // MAC_with_underscores -> sink exists

	// 1) PulseAudio / PipeWire sinks (system + currently connected bluetooth)
	sinks := listSinks()
	slen := len(sinks)
	if slen > 0 {
		for i := 0; i < slen; i++ {
			s := sinks[i]
			if s.Name == "" {
				continue
			}
			isBT := strings.Contains(s.Name, "bluez")
			label := s.Description
			if label == "" || label == "(null)" {
				label = s.Name
			}
			typ := "system"
			mac := ""
			if isBT {
				typ = "bluetooth"
				// sink names look like: bluez_sink.XX_XX_XX_XX_XX_XX.a2dp_sink
				parts := strings.Split(s.Name, ".")
				if len(parts) >= 2 {
					btSinks[parts[1]] = true
					mac = strings.ReplaceAll(parts[1], "_", ":")
				}
			}
			devs = append(devs, Device{Name: s.Name, Label: label, Type: typ, MAC: mac, Connected: true, Paired: true})
		}
	}

	paired := pairedBluetoothMacs()

	// 2) All known bluetooth devices (paired + cached by bluez)
	known := map[string]bool{}
	if out, err := runCmd(5*time.Second, "bluetoothctl", "devices"); err == nil {
		for mac, name := range parseBTDeviceLines(out) {
			known[mac] = true
			macUs := strings.ReplaceAll(mac, ":", "_")
			if btSinks[macUs] {
				// sink already listed — enrich it with MAC / paired flag
				for i := range devs {
					if devs[i].Type == "bluetooth" && strings.Contains(devs[i].Name, macUs) {
						if devs[i].MAC == "" {
							devs[i].MAC = mac
						}
						devs[i].Paired = true
					}
				}
				continue
			}
			devs = append(devs, Device{
				Name:      "bluez_sink." + macUs + ".a2dp_sink",
				Label:     name,
				Type:      "bluetooth",
				MAC:       mac,
				Connected: false,
				Paired:    paired[mac],
			})
		}
	}

	// 3) UNKNOWN devices discovered by the latest scan that bluez
	//    does not (yet) report in `bluetoothctl devices`
	for mac, name := range recentScanResults() {
		if known[mac] {
			continue // already listed above with authoritative data
		}
		macUs := strings.ReplaceAll(mac, ":", "_")
		if btSinks[macUs] {
			continue // already connected as an audio sink
		}
		known[mac] = true
		devs = append(devs, Device{
			Name:      "bluez_sink." + macUs + ".a2dp_sink",
			Label:     name,
			Type:      "bluetooth",
			MAC:       mac,
			Connected: false,
			Paired:    paired[mac],
		})
	}

	// stable, readable order: system sinks first, then bluetooth, alphabetical
	if len(devs) > 0 {
		tail := devs[:]
		sort.SliceStable(tail, func(i, j int) bool {
			if tail[i].Type != tail[j].Type {
				return tail[i].Type == "system"
			}
			return tail[i].Label < tail[j].Label
		})
	}
	return devs
}

// rescanDevices re-detects all audio outputs and bluetooth devices.
// If scanSeconds > 0 it FIRST runs a bluetooth discovery scan, so that
// unknown nearby devices are found and added to the list as well.
func rescanDevices(scanSeconds int) []Device {
	if scanSeconds > 0 {
		if err := scanBluetooth(scanSeconds); err != nil {
			log.Printf("bluetooth scan: %v", err)
		}
	}
	devs := detectDevices()
	devMu.Lock()
	devCache = devs
	devMu.Unlock()
	return devs
}

// scanBluetooth runs discovery so that UNKNOWN nearby bluetooth devices
// become visible. Discovered devices are parsed from the scan output and
// cached (lastScan), so detectDevices() lists them even before bluez adds
// them to its own device cache. They can then be paired via pairBluetooth().
func scanBluetooth(seconds int) error {
	if !scanMu.TryLock() {
		return fmt.Errorf("bluetooth scan is already in progress")
	}
	defer scanMu.Unlock()

	if _, err := exec.LookPath("bluetoothctl"); err != nil {
		return fmt.Errorf("bluetoothctl not found — install bluez")
	}
	if seconds < 3 {
		seconds = 3
	}
	if seconds > 30 {
		seconds = 30
	}

	runCmd(5*time.Second, "bluetoothctl", "power", "on")

	// Preferred: one-shot timed scan (bluez >= 5.55):
	//   bluetoothctl --timeout N scan on
	// Its stdout contains "[NEW] Device <mac> <name>" lines for every
	// discovered (including unknown/unpaired) device.
	start := time.Now()
	out, err := runCmd(time.Duration(seconds+8)*time.Second, "bluetoothctl", "--timeout", strconv.Itoa(seconds), "scan", "on")
	if err == nil || time.Since(start) >= time.Duration(seconds)*time.Second/2 {
		// scan actually ran for (at least) the discovery window — success
		storeScanResults(parseBTDeviceLines(out))
		return nil
	}

	// Fallback for older bluez: start discovery, wait, stop it.
	// Discovered devices get cached by bluez and show up in `bluetoothctl devices`.
	if _, err := runCmd(5*time.Second, "bluetoothctl", "scan", "on"); err != nil {
		return fmt.Errorf("bluetooth scan failed: %v", err)
	}
	time.Sleep(time.Duration(seconds) * time.Second)
	runCmd(5*time.Second, "bluetoothctl", "scan", "off")
	return nil
}

// pairBluetooth pairs, trusts and connects a bluetooth audio device
// (works for both already-paired and freshly discovered unknown devices),
// then waits for its audio sink to appear.
func pairBluetooth(mac string) error {
	if _, err := exec.LookPath("bluetoothctl"); err != nil {
		return fmt.Errorf("bluetoothctl not found — install bluez")
	}
	out, err := runCmd(5*time.Second, "bluetoothctl", "power", "on")
	if err != nil {
		log.Printf("%s", "bluetooth power on failed "+out)
	}
	out, err = runCmd(25*time.Second, "bluetoothctl", "pair", mac) // may already be paired — best effort
	if err != nil {
		log.Printf("%s", "bluetooth pair failed "+out)
	}
	out, err = runCmd(5*time.Second, "bluetoothctl", "trust", mac)
	if err != nil {
		log.Printf("%s", "bluetooth trust failed "+out)
	}
	out, err = runCmd(20*time.Second, "bluetoothctl", "connect", mac)
	if err != nil {
		return fmt.Errorf("bluetooth connect failed: %v (%s)", err, out)
	}
	macUs := strings.ReplaceAll(mac, ":", "_")
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		log.Printf("trying to get audio sink")
		out, err := runCmd(3*time.Second, "pactl", "list", "sinks")
		log.Printf(err.Error(), out)
		if err == nil && strings.Contains(out, macUs) {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("device connected, but audio sink did not appear yet")
}
