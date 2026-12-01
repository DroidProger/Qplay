// main.go
// QPlay — lightweight audio player service with mobile-friendly web interface.
//
// Build:   go build -o qplay .
// Run:     ./qplay
// Open:    http://<host>:8080
//
// Requires: mpv (playback engine, must be in PATH).
// Linux:    pactl (pipewire-pulse or pulseaudio-utils) for audio outputs,
//
//	bluez (bluetoothctl) for bluetooth detection, scanning & pairing.
//
// Settings are stored in config.json next to the binary. No database is used.
package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"

	//"path/filepath"
	"strings"
	"sync"
	"syscall"
)

//go:embed index.html
var webFS embed.FS

type Source struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type Config struct {
	WebInterfacePort int      `json:"web_interface_port"`
	VolumeLevel      int      `json:"volume_level"`
	CurrentSource    int      `json:"current_source"`
	OutputDevice     string   `json:"output_device"`
	Sources          []Source `json:"sources"`
}

var (
	cfgMu sync.Mutex
	cfg   Config

	devMu    sync.Mutex
	devCache []Device

	player = NewPlayer()
)

var configPath string

//func configPath() string {
//	if exe, err := os.Executable(); err == nil {
//		return filepath.Join(filepath.Dir(exe), "config.json")
//	}
//	return "config.json"
//}

// persistLocked writes config.json. Caller must hold cfgMu.
func persistLocked() {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		log.Printf("config marshal error", err)
		return
	}
	p := configPath //()
	err = os.WriteFile(p+".tmp", data, 0666)
	if err != nil {
		log.Printf("config write error", err)
		return
	}
	err = os.Rename(p+".tmp", p)
	if err != nil {
		log.Printf("config saveerror", err)
	}
}

func loadConfig() {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	data, err := os.ReadFile(configPath)
	if err != nil {
		cfg = Config{
			WebInterfacePort: 8080,
			VolumeLevel:      40,
			CurrentSource:    0,
			OutputDevice:     "auto",
			Sources:          []Source{},
		}
		persistLocked()
		log.Printf("created new config file: %s", configPath)
		return
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Printf("config parse error: %v", err)
	}
	if cfg.WebInterfacePort <= 0 {
		cfg.WebInterfacePort = 8080
	}
	cfg.VolumeLevel = clampVol(cfg.VolumeLevel)
	if cfg.OutputDevice == "" {
		cfg.OutputDevice = "auto"
	}
	if cfg.Sources == nil {
		cfg.Sources = []Source{}
	}
	if cfg.CurrentSource < 0 || cfg.CurrentSource >= len(cfg.Sources) {
		cfg.CurrentSource = 0
	}
}

func clampVol(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func decodeBody(r *http.Request) map[string]interface{} {
	var m map[string]interface{}
	defer r.Body.Close()
	json.NewDecoder(r.Body).Decode(&m)
	if m == nil {
		m = map[string]interface{}{}
	}
	return m
}

func respond(w http.ResponseWriter, errMsg string) {
	resp := currentState()
	if errMsg != "" {
		resp["error"] = errMsg
	}
	writeJSON(w, resp)
}

func currentState() map[string]interface{} {
	cfgMu.Lock()
	c := cfg
	cfgMu.Unlock()
	devMu.Lock()
	devs := append([]Device(nil), devCache...)
	devMu.Unlock()
	if devs == nil {
		devs = []Device{}
	}
	selLocal := false
	if c.CurrentSource >= 0 && c.CurrentSource < len(c.Sources) {
		selLocal = isLocalPath(c.Sources[c.CurrentSource].Path)
	}
	st := player.Status(c.CurrentSource, selLocal)
	return map[string]interface{}{
		"config":  c,
		"devices": devs,
		"player":  st,
	}
}

func startPlayback() error {
	cfgMu.Lock()
	idx := cfg.CurrentSource
	vol := cfg.VolumeLevel
	dev := cfg.OutputDevice
	if idx < 0 || idx >= len(cfg.Sources) {
		cfgMu.Unlock()
		return fmt.Errorf("no source selected — add one first")
	}
	src := cfg.Sources[idx]
	cfgMu.Unlock()
	if dev == "" {
		dev = "auto"
	}
	return player.Start(idx, src, dev, vol)
}

/* ---------------- HTTP handlers ---------------- */

func hState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, currentState())
}

func hPlayer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	b := decodeBody(r)
	action, _ := b["action"].(string)
	errMsg := ""

	cfgMu.Lock()
	idx := cfg.CurrentSource
	selLocal := false
	if idx >= 0 && idx < len(cfg.Sources) {
		selLocal = isLocalPath(cfg.Sources[idx].Path)
	}
	cfgMu.Unlock()
	st := player.Status(idx, selLocal)

	switch action {
	case "toggle":
		if st.Active {
			if st.Paused {
				player.Resume()
			} else {
				player.Pause()
			}
		} else if err := startPlayback(); err != nil {
			errMsg = err.Error()
		}
	case "play":
		if err := startPlayback(); err != nil {
			errMsg = err.Error()
		}
	case "pause":
		player.Pause()
	case "next":
		if err := player.Step(1); err != nil {
			errMsg = err.Error()
		}
	case "prev":
		if err := player.Step(-1); err != nil {
			errMsg = err.Error()
		}
	default:
		errMsg = "unknown action"
	}
	respond(w, errMsg)
}

func hVolume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	b := decodeBody(r)
	f, _ := b["level"].(float64)
	lv := clampVol(int(f))
	cfgMu.Lock()
	cfg.VolumeLevel = lv
	persistLocked()
	cfgMu.Unlock()
	if player.IsActive() {
		player.SetVolume(lv)
	}
	respond(w, "")
}

func hSelectSource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	b := decodeBody(r)
	idx := -1
	if f, ok := b["index"].(float64); ok {
		idx = int(f)
	}
	cfgMu.Lock()
	if idx < 0 || idx >= len(cfg.Sources) {
		cfgMu.Unlock()
		respond(w, "invalid source index")
		return
	}
	cfg.CurrentSource = idx
	persistLocked()
	cfgMu.Unlock()

	errMsg := ""
	if player.IsActive() { // already playing → switch to the new source
		if err := startPlayback(); err != nil {
			errMsg = err.Error()
		}
	}
	respond(w, errMsg)
}

func hSaveSource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	b := decodeBody(r)
	name, _ := b["name"].(string)
	path, _ := b["path"].(string)
	path = strings.TrimSpace(path)
	if path == "" {
		respond(w, "link / path is required")
		return
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = path
	}
	idx := -1
	if f, ok := b["index"].(float64); ok {
		idx = int(f)
	}
	cfgMu.Lock()
	if idx >= 0 && idx < len(cfg.Sources) {
		cfg.Sources[idx] = Source{Name: name, Path: path}
	} else {
		cfg.Sources = append(cfg.Sources, Source{Name: name, Path: path})
		if cfg.CurrentSource < 0 || cfg.CurrentSource >= len(cfg.Sources) {
			cfg.CurrentSource = len(cfg.Sources) - 1
		}
	}
	persistLocked()
	cfgMu.Unlock()

	respond(w, "")
}

func hDeleteSource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	b := decodeBody(r)
	idx := -1
	if f, ok := b["index"].(float64); ok {
		idx = int(f)
	}
	cfgMu.Lock()
	if idx < 0 || idx >= len(cfg.Sources) {
		cfgMu.Unlock()
		respond(w, "invalid source index")
		return
	}
	cfg.Sources = append(cfg.Sources[:idx], cfg.Sources[idx+1:]...)
	if cfg.CurrentSource >= len(cfg.Sources) {
		cfg.CurrentSource = 0
	} else if cfg.CurrentSource > idx {
		cfg.CurrentSource--
	}
	persistLocked()
	cfgMu.Unlock()
	if player.IsActive() && player.CurrentIndex() == idx {
		player.Stop()
	}
	respond(w, "")
}

func hSelectDevice(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	b := decodeBody(r)
	name, _ := b["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		respond(w, "device name is required")
		return
	}
	cfgMu.Lock()
	cfg.OutputDevice = name
	persistLocked()
	cfgMu.Unlock()

	errMsg := ""
	if player.IsActive() {
		if err := player.SetDevice(name); err != nil {
			errMsg = "could not switch output device: " + err.Error()
		}
	}
	respond(w, errMsg)
}

func hPairBluetooth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	b := decodeBody(r)
	mac, _ := b["mac"].(string)
	mac = strings.TrimSpace(mac)
	if mac == "" {
		respond(w, "mac address is required")
		return
	}
	errMsg := ""
	if err := pairBluetooth(mac); err != nil {
		errMsg = err.Error()
	}
	rescanDevices(0) // fast re-detect, no discovery scan needed here

	macUs := strings.ReplaceAll(mac, ":", "_")
	found := ""
	devMu.Lock()
	for _, d := range devCache {
		if d.Type == "bluetooth" && d.Connected && strings.Contains(d.Name, macUs) {
			found = d.Name
			break
		}
	}
	devMu.Unlock()

	if found != "" {
		cfgMu.Lock()
		cfg.OutputDevice = found
		persistLocked()
		cfgMu.Unlock()
		if player.IsActive() {
			player.SetDevice(found)
		}
		errMsg = ""
	} else if errMsg == "" {
		errMsg = "device paired, but audio sink not detected yet — try Refresh devices"
	}
	respond(w, errMsg)
}

// hBluetoothScan runs an explicit deep discovery of UNKNOWN nearby
// bluetooth devices. Discovered devices are added to the output list
// (marked "new · not paired") and can be paired with one tap.
func hBluetoothScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	b := decodeBody(r)
	seconds := 12
	if f, ok := b["seconds"].(float64); ok && f >= 3 && f <= 30 {
		seconds = int(f)
	}
	errMsg := ""
	if err := scanBluetooth(seconds); err != nil {
		errMsg = err.Error()
	}
	rescanDevices(0) // rebuild device list including fresh scan results
	respond(w, errMsg)
}

func hRefreshDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "", http.StatusMethodNotAllowed)
		return
	}
	// full re-scan: audio outputs + bluetooth discovery (finds unknown devices)
	rescanDevices(8)

	cfgMu.Lock()
	cur := cfg.OutputDevice
	cfgMu.Unlock()
	if cur != "" && cur != "auto" {
		devMu.Lock()
		exists := false
		for _, d := range devCache {
			if d.Name == cur {
				exists = true
				break
			}
		}
		devMu.Unlock()
		if !exists {
			cfgMu.Lock()
			cfg.OutputDevice = "auto"
			persistLocked()
			cfgMu.Unlock()
			if player.IsActive() {
				player.SetDevice("auto")
			}
		}
	}
	respond(w, "")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

func main() {
	args := os.Args
	args_count := len(args)
	if args_count > 1 {
		if args[1] == "help" {
			fmt.Println("help not ready")
			os.Exit(1)
		} else if args[1] == "version" {
			fmt.Println("version 1.3")
			os.Exit(1)
		} else {
			path := args[1]
			if fileExists(path) {
				configPath = path
				//fmt.Println(config)
			} else {
				fmt.Println("config file not exists")
				os.Exit(1)
			}
		}
	}
	loadConfig()
	// Fast detection on start (audio sinks + already known bluetooth devices),
	// then a background discovery scan so UNKNOWN nearby bluetooth devices
	// are found too and appear in the web interface without blocking startup.
	rescanDevices(0)
	go func() {
		rescanDevices(12)
		log.Printf("startup bluetooth discovery scan finished: %d device(s) visible", len(devCache))
	}()

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(webFS)))
	mux.HandleFunc("/api/state", hState)
	mux.HandleFunc("/api/player", hPlayer)
	mux.HandleFunc("/api/volume", hVolume)
	mux.HandleFunc("/api/select-source", hSelectSource)
	mux.HandleFunc("/api/save-source", hSaveSource)
	mux.HandleFunc("/api/delete-source", hDeleteSource)
	mux.HandleFunc("/api/select-device", hSelectDevice)
	mux.HandleFunc("/api/pair-bluetooth", hPairBluetooth)
	mux.HandleFunc("/api/bluetooth/scan", hBluetoothScan)
	mux.HandleFunc("/api/refresh-devices", hRefreshDevices)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		player.Stop()
		os.Exit(0)
	}()

	cfgMu.Lock()
	port := cfg.WebInterfacePort
	cfgMu.Unlock()
	addr := fmt.Sprintf(":%d", port)
	log.Printf("QPlay web interface: http://0.0.0.0%s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatal(err)
	}
}
