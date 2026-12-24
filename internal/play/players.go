package play

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Player is a video player found on the computer.
type Player struct {
	ID   string `json:"id"`   // "mpv", "vlc", "mpc-hc", "potplayer", "iina", "celluloid"
	Name string `json:"name"` // as menus show it
	Path string `json:"-"`
}

// known are the players looked for, the best for this first: mpv plays a
// video page itself with yt-dlp, in its best quality, and every stream
// format; VLC plays nearly everything.
var known = []struct{ id, name string }{
	{"mpv", "mpv"},
	{"vlc", "VLC"},
	{"iina", "IINA"},
	{"mpc-hc", "MPC-HC"},
	{"potplayer", "PotPlayer"},
	{"celluloid", "Celluloid"},
}

// Players lists the players found, best first.
func Players() []Player {
	var out []Player
	for _, k := range known {
		if p := find(k.id); p != "" {
			out = append(out, Player{ID: k.id, Name: k.name, Path: p})
		}
	}
	return out
}

// lookPath is exec.LookPath; tests replace it.
var lookPath = exec.LookPath

// firstFile is the first of paths that is a file.
func firstFile(paths ...string) string {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// onPath is the first of names found on PATH.
func onPath(names ...string) string {
	for _, n := range names {
		if p, err := lookPath(n); err == nil {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	return ""
}

// Args are the arguments that make player p play address, the proxy's
// address of src. For a video page and mpv, with yt-dlp at ytdlp, mpv is
// given the page instead, which it reads with yt-dlp in its best quality.
func Args(p Player, address string, src Source, ytdlp string) []string {
	title := strings.TrimSpace(src.Title)
	switch p.ID {
	case "mpv":
		var a []string
		if title != "" {
			a = append(a, "--force-media-title="+title)
		}
		if src.Page != "" && ytdlp != "" {
			return append(a, "--script-opts=ytdl_hook-ytdl_path="+ytdlp, "--", src.Page)
		}
		return append(a, "--", address)
	case "vlc":
		var a []string
		if title != "" {
			a = append(a, "--meta-title="+title)
		}
		return append(a, address)
	}
	return []string{address}
}

// Open starts player p on address, without waiting for it.
func Open(p Player, address string, src Source, ytdlp string) error {
	if p.Path == "" {
		return errors.New("no player")
	}
	cmd := exec.Command(p.Path, Args(p, address, src, ytdlp)...)
	cmd.Dir = filepath.Dir(p.Path)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait() // reaped when it closes
	return nil
}
