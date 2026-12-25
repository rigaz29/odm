package mpv

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

// fakeMpv answers commands on the other end of a pipe, sending an event
// before each answer as mpv may.
func fakeMpv(t *testing.T, conn net.Conn) {
	sc := bufio.NewScanner(conn)
	for sc.Scan() {
		var m struct {
			Command []any `json:"command"`
			ID      int   `json:"request_id"`
		}
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Error(err)
			return
		}
		switch m.Command[0] {
		case "quit":
			conn.Close()
			return
		case "bad":
			json.NewEncoder(conn).Encode(map[string]any{"request_id": m.ID, "error": "invalid parameter"})
		default:
			json.NewEncoder(conn).Encode(map[string]any{"event": "property-change", "name": "pause", "data": true})
			json.NewEncoder(conn).Encode(map[string]any{"request_id": m.ID, "error": "success", "data": m.Command})
		}
	}
}

func TestPlayerCommands(t *testing.T) {
	a, b := net.Pipe()
	go fakeMpv(t, b)
	events, exit := make(chan Event, 8), make(chan struct{})
	p := newPlayer(a, Options{OnEvent: func(e Event) { events <- e }, OnExit: func() { close(exit) }})
	data, err := p.Command("seek", 10, "relative")
	if err != nil || string(data) != `["seek",10,"relative"]` {
		t.Fatalf("seek: %s, %v", data, err)
	}
	if e := <-events; e.Name != "pause" || string(e.Data) != "true" {
		t.Fatalf("event %+v", e)
	}
	if _, err := p.Command("bad"); err == nil || !strings.Contains(err.Error(), "invalid parameter") {
		t.Fatalf("a refused command: %v", err)
	}
	p.Close()
	select {
	case <-exit:
	case <-time.After(time.Second):
		t.Fatal("OnExit was not told")
	}
	if _, err := p.Command("seek"); err != ErrClosed {
		t.Fatalf("after the end: %v", err)
	}
}

func TestArgs(t *testing.T) {
	got := strings.Join(args(Options{Window: 42}, "pipe"), " ")
	for _, want := range []string{"--no-config", "--wid=42", "--input-ipc-server=pipe", "--ytdl=no"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	if got := strings.Join(args(Options{YtDlp: `C:\y.exe`}, "p"), " "); strings.Contains(got, "--ytdl=no") || !strings.Contains(got, `ytdl_path=C:\y.exe`) {
		t.Error(got)
	}
}
