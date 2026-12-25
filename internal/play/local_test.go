package play

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// growing is a file that comes in as a test lets it: have bytes from the
// start are readable.
type growing struct {
	mu    sync.Mutex
	path  string
	size  int64
	have  int64
	err   error
	wants []int64 // each Want's offset
	seeks int
}

func (g *growing) Name() string { return "Film (2024).mkv" }
func (g *growing) Size() int64  { return g.size }
func (g *growing) Path() (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.path, nil
}

func (g *growing) Want(ctx context.Context, off, n int64, seek bool) (int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.wants = append(g.wants, off)
	if seek {
		g.seeks++
	}
	if g.err != nil {
		return 0, g.err
	}
	return max(g.have-off, 0), nil
}

func (g *growing) set(f func(*growing)) {
	g.mu.Lock()
	f(g)
	g.mu.Unlock()
}

func newGrowing(t *testing.T, size int) (*growing, []byte) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i * 7)
	}
	path := filepath.Join(t.TempDir(), "film.mkv.odmpart")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return &growing{path: path, size: int64(size)}, data
}

func TestByteRange(t *testing.T) {
	for _, c := range []struct {
		h                   string
		first, last         int64
		ranged, unsatisfied bool
	}{
		{"", 0, 99, false, false},
		{"bytes=0-", 0, 99, true, false},
		{"bytes=10-19", 10, 19, true, false},
		{"bytes=90-200", 90, 99, true, false},
		{"bytes=-30", 70, 99, true, false},
		{"bytes=-300", 0, 99, true, false},
		{"bytes=100-", 0, 0, false, true},
		{"bytes=0-1,5-6", 0, 99, false, false},
		{"bytes=5-2", 0, 99, false, false},
		{"items=0-5", 0, 99, false, false},
	} {
		first, last, ranged, bad := byteRange(c.h, 100)
		if first != c.first || last != c.last || ranged != c.ranged || bad != c.unsatisfied {
			t.Errorf("%q: %d-%d ranged %v bad %v", c.h, first, last, ranged, bad)
		}
	}
}

func TestLocalWaitsForItsBytes(t *testing.T) {
	g, data := newGrowing(t, 3<<20+5)
	p := New(nil)
	defer p.Close()
	addr, err := p.Add(Source{Local: g, Title: "Film"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "/f/"; !bytes.Contains([]byte(addr), []byte(want)) || !bytes.HasSuffix([]byte(addr), []byte("/Film%20%282024%29.mkv")) {
		t.Fatalf("address %s", addr)
	}

	// The bytes come in while the player reads: it gets them all, in
	// order, from where it asked.
	go func() {
		for have := int64(0); have < g.size; have += 700000 {
			g.set(func(g *growing) { g.have = have })
			time.Sleep(30 * time.Millisecond)
		}
		g.set(func(g *growing) { g.have = g.size })
	}()
	req, _ := http.NewRequest(http.MethodGet, addr, nil)
	req.Header.Set("Range", "bytes=1000-")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != "bytes 1000-3145732/3145733" ||
		resp.Header.Get("Content-Type") != "video/x-matroska" || resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("answer %d %v", resp.StatusCode, resp.Header)
	}
	if !bytes.Equal(body, data[1000:]) {
		t.Fatalf("%d bytes, not the file's %d from 1000", len(body), len(data)-1000)
	}
	g.mu.Lock()
	if g.wants[0] != 1000 || g.seeks != 1 {
		t.Errorf("wants %v, %d seeks", g.wants[:min(len(g.wants), 5)], g.seeks)
	}
	g.mu.Unlock()

	// HEAD says the size without waiting; a range past the end is refused.
	resp, err = http.Head(addr)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength != g.size {
		t.Errorf("HEAD: %d, %d bytes", resp.StatusCode, resp.ContentLength)
	}
	req, _ = http.NewRequest(http.MethodGet, addr, nil)
	req.Header.Set("Range", "bytes=9999999-")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable || resp.Header.Get("Content-Range") != "bytes */3145733" {
		t.Errorf("range past the end: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestLocalSaysWhyItCannot(t *testing.T) {
	g, _ := newGrowing(t, 1000)
	g.err = errors.New("the download is paused: start it to watch on")
	p := New(nil)
	defer p.Close()
	addr, err := p.Add(Source{Local: g})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(addr)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("paused")) {
		t.Errorf("%d %q", resp.StatusCode, body)
	}
	// Another token's path is not this file, and a source of the
	// internet is not served as a file.
	resp, err = http.Get(addr[:len(addr)-len("/Film%20%282024%29.mkv")-5] + "beef/x.mkv")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("another token: %d", resp.StatusCode)
	}
}

func TestLocalFileRenamedWhileRead(t *testing.T) {
	g, data := newGrowing(t, 2<<20)
	g.have = g.size
	// Held open by the reader between reads, the file could not be renamed
	// on Windows: each read opens it anew, where it is then.
	f, err := openShared(g.path)
	if err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(filepath.Dir(g.path), "film.mkv")
	if err := os.Rename(g.path, final); err != nil {
		t.Fatalf("renaming a file open for the player: %v", err)
	}
	f.Close()
	g.set(func(g *growing) { g.path = final })
	buf := make([]byte, 4096)
	if n, err := readAt(context.Background(), g, buf, 1<<20); err != nil || n != len(buf) || !bytes.Equal(buf, data[1<<20:1<<20+4096]) {
		t.Fatalf("read after the rename: %d, %v", n, err)
	}
}
