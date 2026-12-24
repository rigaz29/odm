package play

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newProxy(t *testing.T) *Proxy {
	t.Helper()
	p := New(func(string) *http.Client { return http.DefaultClient })
	t.Cleanup(func() { p.Close() })
	return p
}

func get(t *testing.T, addr string, header map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", addr, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

func TestProxyFileRangesAndHeaders(t *testing.T) {
	const body = "0123456789abcdefghij"
	var seen http.Header
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		if r.Header.Get("Referer") != "https://site.example/a/1" {
			http.Error(w, "no referrer", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "v.mp4", time.Time{}, strings.NewReader(body))
	}))
	defer origin.Close()

	p := newProxy(t)
	addr, err := p.Add(Source{URL: origin.URL + "/media/v_720p.mp4?sig=x#t=3", Kind: File,
		Headers: map[string]string{"Referer": "https://site.example/a/1", "Cookie": "s=1", "User-Agent": "UA"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(addr, "http://127.0.0.1:") || !strings.Contains(addr, "/http/127.0.0.1:") ||
		!strings.HasSuffix(addr, "/media/v_720p.mp4?sig=x") {
		t.Fatalf("address %s", addr)
	}
	resp, got := get(t, addr, map[string]string{"Range": "bytes=5-9"})
	if resp.StatusCode != http.StatusPartialContent || got != "56789" || resp.Header.Get("Content-Range") != "bytes 5-9/20" {
		t.Fatalf("range: %d %q %q", resp.StatusCode, got, resp.Header.Get("Content-Range"))
	}
	if resp.Header.Get("Content-Type") != "video/mp4" || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("headers %v", resp.Header)
	}
	if seen.Get("Cookie") != "s=1" || seen.Get("User-Agent") != "UA" {
		t.Errorf("origin saw %v", seen)
	}

	// HEAD, as players ask the size first.
	req, _ := http.NewRequest("HEAD", addr, nil)
	hr, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	hr.Body.Close()
	if hr.StatusCode != 200 || hr.ContentLength != 20 {
		t.Errorf("HEAD %d %d", hr.StatusCode, hr.ContentLength)
	}
}

func TestProxyRefusesWhatItWasNotGiven(t *testing.T) {
	p := newProxy(t)
	addr, err := p.Add(Source{URL: "https://cdn.example/v.mp4"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(addr)
	for _, path := range []string{"/p/0000/https/cdn.example/v.mp4", "/p/" + strings.Split(u.Path, "/")[2] + "/ftp/cdn.example/v", "/other", "/p/x"} {
		resp, _ := get(t, u.Scheme+"://"+u.Host+path, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
	for _, bad := range []string{"", "file:///C:/a.mp4", "ftp://x/y", "not a url"} {
		if _, err := p.Add(Source{URL: bad}); err == nil {
			t.Errorf("Add(%q) took it", bad)
		}
	}
}

func TestProxyHLS(t *testing.T) {
	var cdn *httptest.Server
	var cdnCookie string
	cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnCookie = r.Header.Get("Cookie")
		w.Write([]byte("segment " + r.URL.Path))
	}))
	defer cdn.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old/master.m3u8":
			http.Redirect(w, r, "/hls/master.m3u8", http.StatusFound)
		case "/hls/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Write([]byte("#EXTM3U\r\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",URI=\"audio/en.m3u8\"\r\n#EXT-X-STREAM-INF:BANDWIDTH=1\r\n720p/index.m3u8?t=1\r\n#EXT-X-STREAM-INF:BANDWIDTH=2\r\n/abs/1080p.m3u8\r\n"))
		case "/hls/720p/index.m3u8":
			// Some servers label playlists as plain bytes.
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write([]byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://keys.example/k?id=1\"\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\nseg1.ts\n#EXTINF:4,\n" + cdn.URL + "/seg2.ts\n"))
		default:
			w.Write([]byte("segment " + r.URL.Path))
		}
	}))
	defer origin.Close()

	p := newProxy(t)
	addr, err := p.Add(Source{URL: origin.URL + "/old/master.m3u8", Kind: HLS, Headers: map[string]string{"Cookie": "s=1"}})
	if err != nil {
		t.Fatal(err)
	}
	resp, master := get(t, addr, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/vnd.apple.mpegurl" {
		t.Fatalf("master %d %v", resp.StatusCode, resp.Header)
	}
	token := strings.Split(strings.TrimPrefix(addr, p.base+"/p/"), "/")[0]
	host := strings.TrimPrefix(origin.URL, "http://")
	in := p.base + "/p/" + token + "/http/" + host
	// Relative to where the redirect led; root-relative and full addresses
	// rewritten; line ends kept.
	want := "#EXTM3U\r\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",URI=\"" + in + "/hls/audio/en.m3u8\"\r\n#EXT-X-STREAM-INF:BANDWIDTH=1\r\n" +
		in + "/hls/720p/index.m3u8?t=1\r\n#EXT-X-STREAM-INF:BANDWIDTH=2\r\n" + in + "/abs/1080p.m3u8\r\n"
	if master != want {
		t.Fatalf("master:\n%s\nwant:\n%s", master, want)
	}
	_, media := get(t, in+"/hls/720p/index.m3u8", nil)
	for _, w := range []string{
		`URI="` + p.base + "/p/" + token + `/https/keys.example/k?id=1"`,
		`URI="` + in + `/hls/720p/init.mp4"`,
		in + "/hls/720p/seg1.ts",
		p.base + "/p/" + token + "/http/" + strings.TrimPrefix(cdn.URL, "http://") + "/seg2.ts",
	} {
		if !strings.Contains(media, w) {
			t.Errorf("media playlist lacks %s:\n%s", w, media)
		}
	}
	if _, seg := get(t, in+"/hls/720p/seg1.ts", nil); seg != "segment /hls/720p/seg1.ts" {
		t.Errorf("segment %q", seg)
	}
	// The site's cookie stays with the site: not sent to the CDN.
	if _, seg := get(t, p.base+"/p/"+token+"/http/"+strings.TrimPrefix(cdn.URL, "http://")+"/seg2.ts", nil); seg != "segment /seg2.ts" || cdnCookie != "" {
		t.Errorf("cdn segment %q, cookie %q", seg, cdnCookie)
	}
}

func TestRewriteDASH(t *testing.T) {
	mpd := `<MPD><BaseURL>https://cdn.example/v/</BaseURL><Period><AdaptationSet>` +
		`<SegmentTemplate media="chunk-$RepresentationID$-$Number%05d$.m4s" initialization="/init/$RepresentationID$.mp4?a=1&amp;b=2"/>` +
		`<Representation id="1"><BaseURL>  rel/  </BaseURL></Representation></AdaptationSet></Period></MPD>`
	base, _ := url.Parse("https://site.example/live/manifest.mpd")
	got := string(RewriteDASH([]byte(mpd), func(ref string) string {
		u, _ := base.Parse(ref)
		return "http://127.0.0.1:1/p/t/" + u.Scheme + "/" + u.Host + u.EscapedPath() + map[bool]string{true: "?" + u.RawQuery}[u.RawQuery != ""]
	}))
	for _, w := range []string{
		`<BaseURL>http://127.0.0.1:1/p/t/https/cdn.example/v/</BaseURL>`,
		`media="chunk-$RepresentationID$-$Number%05d$.m4s"`, // relative: as it was
		`initialization="http://127.0.0.1:1/p/t/https/site.example/init/$RepresentationID$.mp4?a=1&amp;b=2"`,
		`<BaseURL>  rel/  </BaseURL>`,
	} {
		if !strings.Contains(got, w) {
			t.Errorf("lacks %s:\n%s", w, got)
		}
	}
}

func TestProxyForgetsIdleSources(t *testing.T) {
	p := newProxy(t)
	now := time.Now()
	p.now = func() time.Time { return now }
	first, _ := p.Add(Source{URL: "https://cdn.example/1.mp4"})
	now = now.Add(idle + time.Minute)
	if _, err := p.Add(Source{URL: "https://cdn.example/2.mp4"}); err != nil {
		t.Fatal(err)
	}
	if resp, _ := get(t, first, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("idle source still served: %d", resp.StatusCode)
	}
	for i := 0; i < maxSources+5; i++ {
		p.Add(Source{URL: "https://cdn.example/n.mp4"})
	}
	if len(p.sources) > maxSources {
		t.Errorf("%d sources kept", len(p.sources))
	}
}

func TestIsPlaylist(t *testing.T) {
	u := func(s string) *url.URL { x, _ := url.Parse(s); return x }
	cases := []struct {
		url, ct string
		want    bool
	}{
		{"https://a/x.m3u8", "", true},
		{"https://a/x", "application/vnd.apple.mpegurl", true},
		{"https://a/x", "audio/x-mpegURL; charset=utf-8", true},
		{"https://a/x.mpd", "application/octet-stream", true},
		{"https://a/x", "application/dash+xml", true},
		{"https://a/x.m3u8", "video/mp2t", false}, // a segment named oddly
		{"https://a/x.mp4", "", false},
	}
	for _, c := range cases {
		if got := isPlaylist(u(c.url), c.ct); got != c.want {
			t.Errorf("isPlaylist(%s, %q) = %v", c.url, c.ct, got)
		}
	}
}

func TestPlayerArgs(t *testing.T) {
	src := Source{Title: "My video", Page: "https://www.youtube.com/watch?v=aaaaaaaaaaa"}
	got := strings.Join(Args(Player{ID: "mpv"}, "http://127.0.0.1:1/p/t/x", src, `C:\yt-dlp.exe`), " | ")
	if got != `--force-media-title=My video | --script-opts=ytdl_hook-ytdl_path=C:\yt-dlp.exe | -- | https://www.youtube.com/watch?v=aaaaaaaaaaa` {
		t.Errorf("mpv page: %s", got)
	}
	got = strings.Join(Args(Player{ID: "mpv"}, "http://127.0.0.1:1/p/t/x", Source{}, ""), " | ")
	if got != "-- | http://127.0.0.1:1/p/t/x" {
		t.Errorf("mpv: %s", got)
	}
	if got := strings.Join(Args(Player{ID: "vlc"}, "A", src, ""), " | "); got != "--meta-title=My video | A" {
		t.Errorf("vlc: %s", got)
	}
	if got := strings.Join(Args(Player{ID: "potplayer"}, "A", src, ""), " | "); got != "A" {
		t.Errorf("potplayer: %s", got)
	}
}
