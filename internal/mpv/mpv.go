// Package mpv runs mpv inside a window of ODM's and drives it over its
// JSON IPC (https://mpv.io/manual/stable/#json-ipc): ODM's page draws the
// controls, mpv the video under them.
//
// Gotchas:
//   - mpv runs with no configuration, scripts or key bindings of the
//     person's: the page is the only one that controls it.
//   - mpv ends by itself when the window it draws in is destroyed.
//   - Only Windows has the pipe and the window to draw in (dial_windows.go);
//     elsewhere Start fails and the page plays in the web view.
package mpv

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrClosed is returned once mpv has ended.
var ErrClosed = errors.New("the player has closed")

// callTimeout bounds the wait for mpv's answer to a command.
const callTimeout = 10 * time.Second

// Options start an mpv.
type Options struct {
	Program string  // mpv.exe
	Window  uintptr // the window it draws in
	YtDlp   string  // yt-dlp, for video pages; "" when there is none
	Args    []string
	// OnEvent is told each event, one at a time; it must not block on a
	// Command. OnExit is told once mpv ended.
	OnEvent func(Event)
	OnExit  func()
}

// Event is an event of mpv's: a property that changed ("property-change",
// Name and Data), "file-loaded", "end-file" (Reason and FileError)...
type Event struct {
	Event     string          `json:"event"`
	Name      string          `json:"name"`
	Data      json.RawMessage `json:"data"`
	Reason    string          `json:"reason"`
	FileError string          `json:"file_error"`
}

// Player is a running mpv.
type Player struct {
	conn io.ReadWriteCloser
	cmd  *exec.Cmd
	done chan struct{} // closed once the connection ended

	mu   sync.Mutex
	id   int
	wait map[int]chan reply
}

type reply struct {
	ID    int             `json:"request_id"`
	Error string          `json:"error"`
	Data  json.RawMessage `json:"data"`
}

// args are mpv's arguments for o, listening on pipe.
func args(o Options, pipe string) []string {
	a := []string{
		"--no-config", "--load-scripts=no", "--terminal=no",
		"--input-ipc-server=" + pipe, "--wid=" + strconv.FormatUint(uint64(o.Window), 10),
		"--idle=yes", "--keep-open=yes", "--keep-open-pause=no", "--force-window=yes",
		// The page draws the controls and takes the keys.
		"--osc=no", "--osd-level=0", "--input-default-bindings=no", "--input-vo-keyboard=no", "--input-cursor=no",
		"--hwdec=auto-safe",
		// A torrent's next piece can take minutes to come.
		"--network-timeout=900",
		"--cache=yes", "--demuxer-max-bytes=128MiB", "--demuxer-max-back-bytes=64MiB",
		"--volume-max=150", "--sub-auto=no",
	}
	if o.YtDlp != "" {
		a = append(a, "--script-opts=ytdl_hook-ytdl_path="+o.YtDlp, "--ytdl-format=bestvideo[height<=?1080]+bestaudio/best")
	} else {
		a = append(a, "--ytdl=no")
	}
	return append(a, o.Args...)
}

// Start runs mpv and connects to it.
func Start(ctx context.Context, o Options) (*Player, error) {
	pipe, err := pipeName()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(o.Program, args(o, pipe)...)
	hide(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting mpv: %w", err)
	}
	ended := make(chan struct{})
	go func() { cmd.Wait(); close(ended) }()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		conn, err := dial(pipe)
		if err == nil {
			p := newPlayer(conn, o)
			p.cmd = cmd
			return p, nil
		}
		select {
		case <-ended:
			return nil, errors.New("mpv ended as it started")
		case <-ctx.Done():
			cmd.Process.Kill()
			return nil, fmt.Errorf("mpv does not answer: %w", err)
		case <-time.After(30 * time.Millisecond):
		}
	}
}

func newPlayer(conn io.ReadWriteCloser, o Options) *Player {
	p := &Player{conn: conn, done: make(chan struct{}), wait: map[int]chan reply{}}
	go p.read(o)
	return p
}

// read takes mpv's lines until the connection ends.
func (p *Player) read(o Options) {
	sc := bufio.NewScanner(p.conn)
	sc.Buffer(nil, 4<<20) // a track list can be long
	for sc.Scan() {
		var ev Event
		if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.Event != "" {
			if o.OnEvent != nil {
				o.OnEvent(ev)
			}
			continue
		}
		var r reply
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		p.mu.Lock()
		c := p.wait[r.ID]
		delete(p.wait, r.ID)
		p.mu.Unlock()
		if c != nil {
			c <- r
		}
	}
	close(p.done)
	p.conn.Close()
	if o.OnExit != nil {
		o.OnExit()
	}
}

// Command sends a command, such as ("seek", 10, "relative"), and returns
// its answer's data.
func (p *Player) Command(command ...any) (json.RawMessage, error) {
	c := make(chan reply, 1)
	p.mu.Lock()
	p.id++
	id := p.id
	line, err := json.Marshal(map[string]any{"command": command, "request_id": id})
	if err == nil {
		p.wait[id] = c
		_, err = p.conn.Write(append(line, '\n'))
	}
	if err != nil {
		delete(p.wait, id)
	}
	p.mu.Unlock()
	if err != nil {
		select {
		case <-p.done:
			return nil, ErrClosed
		default:
		}
		return nil, err
	}
	t := time.NewTimer(callTimeout)
	defer t.Stop()
	select {
	case r := <-c:
		if r.Error != "success" {
			return nil, fmt.Errorf("mpv: %v: %s", command[0], r.Error)
		}
		return r.Data, nil
	case <-p.done:
		return nil, ErrClosed
	case <-t.C:
		p.mu.Lock()
		delete(p.wait, id)
		p.mu.Unlock()
		return nil, fmt.Errorf("mpv: %v: no answer", command[0])
	}
}

// Set sets a property.
func (p *Player) Set(name string, value any) error {
	_, err := p.Command("set_property", name, value)
	return err
}

// Observe has OnEvent told of each change of the properties, starting
// with what they are now.
func (p *Player) Observe(names ...string) error {
	for i, n := range names {
		if _, err := p.Command("observe_property", i+1, n); err != nil {
			return err
		}
	}
	return nil
}

// Close ends mpv, by force when it does not go by itself.
func (p *Player) Close() {
	p.mu.Lock()
	p.conn.Write([]byte(`{"command":["quit"]}` + "\n"))
	p.mu.Unlock()
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
		if p.cmd != nil {
			p.cmd.Process.Kill()
		}
		p.conn.Close()
	}
}

// Subtitle reports whether name is a subtitle file mpv reads.
func Subtitle(name string) bool {
	for _, e := range []string{".srt", ".ass", ".ssa", ".vtt", ".sub", ".sup"} {
		if strings.HasSuffix(strings.ToLower(name), e) {
			return true
		}
	}
	return false
}
