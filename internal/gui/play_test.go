package gui

import (
	"context"
	"errors"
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
	info := svc.PlayInfo("v1", false)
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
	if again := svc.PlayInfo("v1", false); again.Src != info.Src {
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

	if info := svc.PlayInfo("v99", false); info.Error == "" {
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
	if info := svc.PlayInfo("v1", false); info.Kind != "hls" || !strings.Contains(info.Src, "/https/cdn.example/live/master.m3u8") {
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

// fakeTorrents is a torrent backend that downloads nothing and says each
// file is all there.
type fakeTorrents struct{}

func (fakeTorrents) Inspect(ctx context.Context, file, magnet string) (engine.TorrentMeta, error) {
	return engine.TorrentMeta{}, errors.New("no")
}
func (fakeTorrents) Add(ctx context.Context, a engine.TorrentAdd) error { return nil }
func (fakeTorrents) Watch(id string) (<-chan engine.TorrentEvent, func()) {
	return make(chan engine.TorrentEvent), func() {}
}
func (fakeTorrents) Pause(ctx context.Context, id string) error { return nil }
func (fakeTorrents) SetFiles(ctx context.Context, id string, names map[int]string, priorities []int) error {
	return nil
}
func (fakeTorrents) Rename(ctx context.Context, id string, names map[int]string) error { return nil }
func (fakeTorrents) Move(ctx context.Context, id, savePath string) error               { return nil }
func (fakeTorrents) SetLimits(ctx context.Context, id string, download, upload int64) error {
	return nil
}
func (fakeTorrents) Reconfigure() {}
func (fakeTorrents) Detail(ctx context.Context, id string) (engine.TorrentDetail, error) {
	return engine.TorrentDetail{}, nil
}
func (fakeTorrents) Remove(ctx context.Context, id string, deleteFiles bool) error { return nil }
func (fakeTorrents) Stream(ctx context.Context, id string, index int, off, n, ahead int64, clear bool) (int64, error) {
	return n, nil
}

// Play on a torrent's file in the New Download window adds the torrent as
// a download that runs, with that file in it, and opens the player on it.
func TestPlayATorrentsFile(t *testing.T) {
	prev, prevDir := engine.Torrents, engine.TorrentDir
	engine.Torrents, engine.TorrentDir = fakeTorrents{}, t.TempDir()
	t.Cleanup(func() { engine.Torrents, engine.TorrentDir = prev, prevDir })
	svc, mgr := newTestService(t)
	w := &stubWindows{}
	svc.windows = w
	addr := "https://example.com/Season.torrent"
	svc.torrents = map[string]*torrentProbe{addr: {state: TorrentProbe{Name: "Season", Files: []TorrentFileRow{
		{Path: "Season/01.mkv", Size: 100},
		{Path: ".pad/1", Size: 4, Pad: true},
		{Path: "Season/02 The_Return.mkv", Size: 200},
	}}}}
	if err := svc.Play(CreateRequest{URL: addr}); err == nil {
		t.Fatal("a torrent played as an address")
	}
	if err := svc.PlayNewTorrent(CreateRequest{URL: addr, Skip: []int{0, 2}}, 2); err != nil {
		t.Fatal(err)
	}
	list := mgr.List()
	if len(list) != 1 {
		t.Fatalf("%d downloads", len(list))
	}
	tj, _ := mgr.Torrent(list[0].ID)
	if !tj.Files[0].Skip || tj.Files[2].Skip {
		t.Fatalf("files %+v", tj.Files)
	}
	got := w.got()
	token, ok := strings.CutPrefix(got[strings.LastIndex(got, "play "):], "play ")
	if !ok {
		t.Fatalf("opened %q", got)
	}
	info := svc.PlayInfo(token, false)
	if info.Error != "" || info.Kind != "file" || info.Title != "02 The Return" || info.Download ||
		!strings.Contains(info.Src, "/f/") || !strings.HasSuffix(info.Src, "/02%20The_Return.mkv") {
		t.Fatalf("info %+v", info)
	}
	if err := svc.PlayDownload(token); err == nil {
		t.Error("Download offered for a torrent's file")
	}
	// The same torrent again plays from the download in the list.
	if err := svc.PlayNewTorrent(CreateRequest{URL: addr}, 0); err != nil {
		t.Fatal(err)
	}
	if n := len(mgr.List()); n != 1 {
		t.Fatalf("%d downloads", n)
	}
	if err := svc.PlayTorrent(list[0].ID, 1); err == nil {
		t.Error("the pad plays")
	}
}
