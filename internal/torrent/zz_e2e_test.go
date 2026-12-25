package torrent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"odm/internal/engine"
	"odm/internal/play"
)

func TestZZPlayWhileItDownloads(t *testing.T) {
	helper := os.Getenv("ZZ_HELPER")
	if helper == "" {
		t.Skip()
	}
	src, err := os.ReadFile(os.Getenv("ZZ_SOURCE"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{Program: func(context.Context) (string, error) { return helper, nil }, Log: t.Logf}
	defer s.Close()
	prev, prevDir := engine.Torrents, engine.TorrentDir
	engine.Torrents, engine.TorrentDir = s, t.TempDir()
	defer func() { engine.Torrents, engine.TorrentDir = prev, prevDir }()
	m := engine.NewManager(engine.Settings{Dir: os.Getenv("ZZ_OUT"), Concurrent: 3}, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Begin(ctx)
	info := m.Create(engine.AddOptions{URL: os.Getenv("ZZ_TORRENT"), Torrent: &engine.TorrentJob{}, Start: true})
	var tj engine.TorrentJob
	for i := 0; ; i++ {
		tj, _ = m.Torrent(info.ID)
		if len(tj.Files) > 0 {
			break
		}
		if i > 200 {
			t.Fatalf("no files: %+v", m.List())
		}
		time.Sleep(100 * time.Millisecond)
	}
	start := time.Now()
	tp, err := m.PlayTorrent(info.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := play.New(nil)
	defer p.Close()
	addr, err := p.Add(play.Source{Local: tp})
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(os.Getenv("ZZ_ADDR"), []byte(addr), 0o644)
	done := func() string {
		d, _ := m.Get(info.ID)
		return fmt.Sprintf("%s %.1f/%.1f MB", d.Status, float64(d.Done)/1e6, float64(d.Total)/1e6)
	}
	get := func(rng string, n int64) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, addr, nil)
		req.Header.Set("Range", rng)
		t0 := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var first, last int64
		fmt.Sscanf(strings.TrimPrefix(resp.Header.Get("Content-Range"), "bytes "), "%d-%d", &first, &last)
		buf := make([]byte, n)
		k, err := io.ReadFull(resp.Body, buf)
		if err != nil {
			t.Fatalf("%s: %d bytes, %v", rng, k, err)
		}
		if !bytes.Equal(buf, src[first:first+n]) {
			t.Fatalf("%s: the bytes are not the file's", rng)
		}
		t.Logf("%s: %d status, %d bytes at %d in %v; download %s", rng, resp.StatusCode, n, first, time.Since(t0).Round(time.Millisecond), done())
	}
	get("bytes=0-", 1<<20)
	get(fmt.Sprintf("bytes=%d-", int64(len(src))-(2<<20)), 2<<20)
	get(fmt.Sprintf("bytes=%d-", int64(len(src))/2), 1<<20)
	t.Logf("all three in %v", time.Since(start).Round(time.Millisecond))
	hold, _ := time.ParseDuration(os.Getenv("ZZ_HOLD"))
	time.Sleep(hold)
	t.Logf("at the end: %s", done())
}
