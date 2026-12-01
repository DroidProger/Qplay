// player.go
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var ipcSeq int64

type Player struct {
	mu    sync.Mutex
	cmd   *exec.Cmd
	sock  string
	index int
	local bool
}

type PlayerStatus struct {
	Active  bool   `json:"active"`
	Playing bool   `json:"playing"`
	Paused  bool   `json:"paused"`
	Title   string `json:"title"`
	Pos     int    `json:"pos"`
	Count   int    `json:"count"`
	Local   bool   `json:"local"`
	Index   int    `json:"index"`
}

func NewPlayer() *Player {
	return &Player{
		sock:  filepath.Join(os.TempDir(), fmt.Sprintf("qplay-mpv-%d.sock", os.Getpid())),
		index: -1,
	}
}

var audioExts = map[string]bool{
	".mp3": true, ".flac": true, ".wav": true, ".ogg": true, ".oga": true,
	".m4a": true, ".m4b": true, ".aac": true, ".opus": true, ".wma": true,
	".mka": true, ".aiff": true, ".aif": true, ".ape": true, ".alac": true,
}

func isAudioFile(p string) bool {
	return audioExts[strings.ToLower(filepath.Ext(p))]
}

func isLocalPath(path string) bool {
	low := strings.ToLower(strings.TrimSpace(path))
	for _, p := range []string{"http://", "https://", "rtsp://", "rtmp://", "mms://", "srt://", "udp://", "rtp://"} {
		if strings.HasPrefix(low, p) {
			return false
		}
	}
	return true
}

// expandSource resolves a source path into mpv playlist entries.
// Directories are scanned for audio files, .m3u/.m3u8 are handed to mpv directly.
func expandSource(path string) ([]string, bool) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, true
	}
	if !isLocalPath(path) {
		return []string{path}, false // network stream
	}
	st, err := os.Stat(path)
	if err != nil {
		return []string{path}, true // let mpv report the error
	}
	if st.IsDir() {
		var files []string
		filepath.WalkDir(path, func(p string, d os.DirEntry, werr error) error {
			if werr != nil {
				return nil
			}
			if !d.IsDir() && isAudioFile(p) {
				files = append(files, p)
			}
			return nil
		})
		sort.Strings(files)
		return files, true
	}
	return []string{path}, true // single file or m3u/m3u8 playlist
}

func (p *Player) Start(index int, src Source, device string, volume int) error {
	entries, local := expandSource(src.Path)
	if len(entries) == 0 {
		return fmt.Errorf("no audio files found in %q", src.Path)
	}
	if _, err := exec.LookPath("mpv"); err != nil {
		return fmt.Errorf("mpv is not installed or not in PATH")
	}
	if device == "" {
		device = "auto"
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopLocked()
	os.Remove(p.sock)

	args := []string{
		"--no-video",
		"--really-quiet",
		"--no-terminal",
		"--input-ipc-server=" + p.sock,
		"--audio-device=pulse/" + device,
		"--volume=" + strconv.Itoa(clampVol(volume)),
	}
	args = append(args, entries...)

	cmd := exec.Command("mpv", args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start mpv: %v", err)
	}
	p.cmd = cmd
	p.index = index
	p.local = local

	go func() {
		cmd.Wait()
		p.mu.Lock()
		if p.cmd == cmd {
			p.cmd = nil
		}
		p.mu.Unlock()
	}()
	return nil
}

// stopLocked kills mpv. Caller must hold p.mu.
func (p *Player) stopLocked() {
	if p.cmd != nil {
		if p.cmd.Process != nil {
			p.cmd.Process.Kill()
		}
		p.cmd = nil
	}
	os.Remove(p.sock)
}

func (p *Player) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopLocked()
}

func (p *Player) IsActive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cmd != nil
}

func (p *Player) CurrentIndex() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd == nil {
		return -1
	}
	return p.index
}

// ipc sends one command to mpv's JSON IPC socket and waits for the matching reply.
func (p *Player) ipc(command ...interface{}) (map[string]interface{}, error) {
	conn, err := net.DialTimeout("unix", p.sock, 700*time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	id := atomic.AddInt64(&ipcSeq, 1)
	raw, _ := json.Marshal(map[string]interface{}{"command": command, "request_id": id})
	raw = append(raw, '\n')

	conn.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := conn.Write(raw); err != nil {
		return nil, err
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var m map[string]interface{}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if rid, ok := m["request_id"].(float64); ok && int64(rid) == id {
			return m, nil
		}
	}
	return nil, fmt.Errorf("mpv ipc: no response")
}

func (p *Player) setProp(name string, value interface{}) error {
	_, err := p.ipc("set_property", name, value)
	return err
}

func (p *Player) getProp(name string) (interface{}, bool) {
	resp, err := p.ipc("get_property", name)
	if err != nil {
		return nil, false
	}
	v, ok := resp["data"]
	return v, ok
}

func (p *Player) Pause()                   { p.setProp("pause", true) }
func (p *Player) Resume()                  { p.setProp("pause", false) }
func (p *Player) SetVolume(v int)          { p.setProp("volume", clampVol(v)) }
func (p *Player) SetDevice(n string) error { return p.setProp("audio-device", n) }

func (p *Player) Step(delta int) error {
	if !p.IsActive() {
		return fmt.Errorf("player is not active")
	}
	if delta > 0 {
		_, err := p.ipc("playlist-next")
		return err
	}
	_, err := p.ipc("playlist-prev")
	return err
}

func (p *Player) Status(selIndex int, selLocal bool) PlayerStatus {
	p.mu.Lock()
	active := p.cmd != nil
	idx := p.index
	local := p.local
	p.mu.Unlock()

	if !active {
		return PlayerStatus{Index: selIndex, Local: selLocal}
	}
	st := PlayerStatus{Active: true, Playing: true, Index: idx, Local: local}
	if v, ok := p.getProp("pause"); ok {
		if b, ok2 := v.(bool); ok2 {
			st.Paused = b
			st.Playing = !b
		}
	}
	if v, ok := p.getProp("media-title"); ok {
		if s, ok2 := v.(string); ok2 {
			st.Title = s
		}
	}
	if v, ok := p.getProp("playlist-pos"); ok {
		if f, ok2 := v.(float64); ok2 && f >= 0 {
			st.Pos = int(f)
		}
	}
	if v, ok := p.getProp("playlist-count"); ok {
		if f, ok2 := v.(float64); ok2 {
			st.Count = int(f)
		}
	}
	return st
}
