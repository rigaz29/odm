package gui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"odm/internal/engine"
	"odm/internal/media"
)

func TestPlayFromTheBrowser(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://site.example/a/1" {
			http.Error(w, "no referrer", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Write([]byte("video bytes"))
	}))
	defer origin.Close()
	svc, _ := newTestService(t)
	w := &stubWindows{}
	svc.windows = w

	svc.openPlay(engine.AddOptions{URL: origin.URL + "/v/clip_720p.mp4", FileName: "Album_2.mp4",
		Headers: map[string]string{"Referer": "https://site.example/a/1"}})
	if got := w.got(); got != "play v1" {
		t.Fatalf("opened %q", got)
	}
	info := svc.PlayInfo("v1")
	if info.Error != "" || info.Kind != "file" || info.Title != "Album 2" || !strings.HasPrefix(info.Src, "http://127.0.0.1:") {
		t.Fatalf("info %+v", info)
	}
	resp, err := http.Get(info.Src)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "video bytes" {
		t.Fatalf("played %d %q", resp.StatusCode, body)
	}
	// The same address again: read once.
	if again := svc.PlayInfo("v1"); again.Src != info.Src {
		t.Fatalf("read again: %s", again.Src)
	}

	// Download it after all: the New Download window, with the headers.
	if err := svc.PlayDownload("v1"); err != nil {
		t.Fatal(err)
	}
	if got := w.got(); !strings.HasSuffix(got, ", add p2") {
		t.Fatalf("opened %q", got)
	}
	if pre := svc.prefill("p2"); pre.Headers["Referer"] != "https://site.example/a/1" || pre.FileName != "Album_2.mp4" {
		t.Fatalf("prefill %+v", pre)
	}

	if info := svc.PlayInfo("v99"); info.Error == "" {
		t.Fatal("an unknown token played")
	}
	if err := svc.PlayExternal("v1", "no-such-player"); err == nil {
		t.Fatal("an unknown player opened")
	}
}

func TestPlayFromTheNewDownloadWindow(t *testing.T) {
	svc, _ := newTestService(t)
	w := &stubWindows{}
	svc.windows = w
	if err := svc.Play(CreateRequest{URL: "https://cdn.example/live/master.m3u8", FileName: "Live"}); err != nil {
		t.Fatal(err)
	}
	p := svc.played("v1")
	if p == nil || p.opts.Stream == nil || p.opts.Stream.Kind != media.KindHLS || p.opts.Stream.Manifest != "https://cdn.example/live/master.m3u8" {
		t.Fatalf("played %+v", p)
	}
	if info := svc.PlayInfo("v1"); info.Kind != "hls" || !strings.Contains(info.Src, "/https/cdn.example/live/master.m3u8") {
		t.Fatalf("info %+v", info)
	}
	for _, bad := range []string{"", "ftp://h/v.mp4", "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"} {
		if err := svc.Play(CreateRequest{URL: bad}); err == nil {
			t.Errorf("Play(%q) opened", bad)
		}
	}
	// A browser hand-off keeps its cookies for its own site only.
	tok := svc.keepPrefill(engine.AddOptions{URL: "https://site.example/v.mp4", Headers: map[string]string{"Cookie": "s=1", "Referer": "https://site.example/"}})
	if err := svc.Play(CreateRequest{Token: tok, URL: "https://other.example/v.mp4"}); err != nil {
		t.Fatal(err)
	}
	asks := strings.Split(w.got(), "play ")
	if h := svc.played(asks[len(asks)-1]).opts.Headers; h["Cookie"] != "" || h["Referer"] != "https://site.example/" {
		t.Fatalf("headers %+v", h)
	}
}

func TestPlayTitle(t *testing.T) {
	for _, c := range []struct {
		o    engine.AddOptions
		want string
	}{
		{engine.AddOptions{FileName: "Test_album_-_Site_2.mp4"}, "Test album - Site 2"},
		{engine.AddOptions{FileName: "Live_show"}, "Live show"},
		{engine.AddOptions{URL: "https://cdn.example/v/clip_720p.mp4?sig=1#t=3"}, "clip 720p"},
	} {
		if got := playTitle(c.o); got != c.want {
			t.Errorf("playTitle(%+v) = %q, want %q", c.o, got, c.want)
		}
	}
}
