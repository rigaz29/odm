// Package play lets a video be watched without downloading it: a proxy on
// 127.0.0.1 fetches it as the browser would (its referrer, cookies and
// user agent), so ODM's player window or a player on the computer (VLC,
// mpv) can read it, and finds those players.
//
// A video is reached under /p/<token>/<scheme>/<host>/<path>?<query>: the
// address it came from, inside the token's folder. A playlist (HLS) or
// manifest (DASH) that names its pieces relative to itself then names
// them under the same token without being changed; the addresses it gives
// in full, or from the root of its host, are rewritten to that form.
//
// A file on this computer that is still being written (a torrent's video
// while it downloads) is served under /f/<token>/<name> (local.go).
package play

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Kind is how a source plays.
type Kind string

const (
	// File is one video file, read in ranges as the player seeks.
	File Kind = "file"
	// HLS is an HLS playlist (.m3u8), master or one quality.
	HLS Kind = "hls"
	// DASH is a DASH manifest (.mpd).
	DASH Kind = "dash"
)

// Source is a video to play: its address, what to fetch it with (the
// browser's Referer, Cookie, User-Agent...), and how it plays.
type Source struct {
	URL     string
	Headers map[string]string
	Kind    Kind
	Title   string
	// Page is the video page yt-dlp read it from, for a player that reads
	// such pages itself (mpv), in its best quality.
	Page string
	// Local is a file on this computer still being written, served in
	// place of URL.
	Local Growing
}

const (
	// idle is how long an address keeps working after it was last read:
	// a paused video goes on later.
	idle = 6 * time.Hour
	// maxSources caps the addresses kept; the least recently read goes.
	maxSources = 64
	// maxPlaylist caps a playlist or manifest read to rewrite.
	maxPlaylist = 16 << 20
)

type entry struct {
	src    Source
	host   string // the source's host, the one its cookies are for
	client *http.Client
	used   time.Time
}

// Proxy serves Sources on 127.0.0.1. The zero value is not usable; see New.
type Proxy struct {
	// client makes a source's client: guarded so that a playlist from the
	// internet cannot send its reader into the local network.
	client func(manifest string) *http.Client
	now    func() time.Time

	mu      sync.Mutex
	base    string // http://127.0.0.1:port, "" until the first Add
	srv     *http.Server
	sources map[string]*entry
}

// New makes a proxy whose requests go through client(source address).
func New(client func(manifest string) *http.Client) *Proxy {
	return &Proxy{client: client, now: time.Now, sources: map[string]*entry{}}
}

// Add keeps src and returns the address to play it at. The proxy starts
// listening on the first call.
func (p *Proxy) Add(src Source) (string, error) {
	if src.Local != nil {
		return p.addLocal(src)
	}
	u, err := url.Parse(strings.TrimSpace(src.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("only an http or https address can be played")
	}
	u.Fragment = ""
	src.URL = u.String()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(b[:])

	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.listenLocked(); err != nil {
		return "", err
	}
	p.pruneLocked()
	p.sources[token] = &entry{src: src, host: strings.ToLower(u.Host), client: p.client(src.URL), used: p.now()}
	return p.mirror(token, u), nil
}

func (p *Proxy) listenLocked() error {
	if p.base != "" {
		return nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("the player cannot listen on this computer: %w", err)
	}
	p.base = "http://" + ln.Addr().String()
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go p.srv.Serve(ln)
	return nil
}

// Close stops the proxy.
func (p *Proxy) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.srv == nil {
		return nil
	}
	return p.srv.Close()
}

// pruneLocked drops the addresses not read for a while, and over the cap
// the least recently read.
func (p *Proxy) pruneLocked() {
	now := p.now()
	for t, e := range p.sources {
		if now.Sub(e.used) > idle {
			delete(p.sources, t)
		}
	}
	for len(p.sources) >= maxSources {
		oldest := ""
		for t, e := range p.sources {
			if oldest == "" || e.used.Before(p.sources[oldest].used) {
				oldest = t
			}
		}
		delete(p.sources, oldest)
	}
}

// mirror is where the proxy serves the address u for token.
func (p *Proxy) mirror(token string, u *url.URL) string {
	s := p.base + "/p/" + token + "/" + u.Scheme + "/" + u.Host + u.EscapedPath()
	if u.EscapedPath() == "" {
		s += "/"
	}
	if u.RawQuery != "" {
		s += "?" + u.RawQuery
	}
	return s
}

// origin is the address a request under /p/<token>/ stands for.
func origin(r *http.Request) (token string, u *url.URL, ok bool) {
	rest, found := strings.CutPrefix(r.URL.EscapedPath(), "/p/")
	if !found {
		return "", nil, false
	}
	parts := strings.SplitN(rest, "/", 4)
	if len(parts) < 3 || (parts[1] != "http" && parts[1] != "https") || parts[2] == "" {
		return "", nil, false
	}
	path := "/"
	if len(parts) == 4 {
		path += parts[3]
	}
	u, err := url.Parse(parts[1] + "://" + parts[2] + path)
	if err != nil || u.Host != parts[2] {
		return "", nil, false
	}
	u.RawQuery = r.URL.RawQuery
	return parts[0], u, true
}

// forwarded are the player's request headers passed on: seeking, and
// checks of what it holds already.
var forwarded = []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since"}

// passed are the answer's headers passed back.
var passed = []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag", "Cache-Control", "Expires"}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The page in ODM's player window reads playlists with fetch (hls.js)
	// from another origin. The token is what keeps others out.
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Headers", "Range, If-Range")
	h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if token, ok := localToken(r); ok {
		if e := p.use(w, token); e != nil && e.src.Local != nil {
			serveLocal(w, r, e.src.Local)
		} else if e != nil {
			http.NotFound(w, r)
		}
		return
	}
	token, u, ok := origin(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	e := p.use(w, token)
	if e == nil || e.src.Local != nil {
		if e != nil {
			http.NotFound(w, r)
		}
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for k, v := range e.src.Headers {
		// The browser's cookies and credentials are its site's: they go
		// to the video's own host, not to the hosts its pieces are on.
		if (strings.EqualFold(k, "Cookie") || strings.EqualFold(k, "Authorization")) && !strings.EqualFold(u.Host, e.host) {
			continue
		}
		req.Header.Set(k, v)
	}
	for _, k := range forwarded {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	playlist := isPlaylist(u, "")
	if playlist {
		// Read whole, to rewrite: a range of a playlist is no use.
		req.Header.Del("Range")
		req.Header.Del("If-Range")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		if r.Context().Err() == nil {
			http.Error(w, "ODM could not fetch the video: "+err.Error(), http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()

	ok2xx := resp.StatusCode >= 200 && resp.StatusCode < 300
	if ok2xx && r.Method == http.MethodGet && (playlist || isPlaylist(u, resp.Header.Get("Content-Type"))) {
		p.servePlaylist(w, resp, token, u)
		return
	}
	for _, k := range passed {
		if v := resp.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodGet {
		io.Copy(w, resp.Body)
	}
}

// use is the source of token, marked as read now; nil, with the answer
// written, when there is none.
func (p *Proxy) use(w http.ResponseWriter, token string) *entry {
	p.mu.Lock()
	e := p.sources[token]
	if e != nil {
		e.used = p.now()
	}
	p.mu.Unlock()
	if e == nil {
		http.Error(w, "this video is no longer open in ODM", http.StatusNotFound)
	}
	return e
}

// isPlaylist reports an HLS playlist or DASH manifest, by its type or,
// when the server does not say (or says octet-stream), its name.
func isPlaylist(u *url.URL, contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	switch {
	case strings.Contains(ct, "mpegurl"), ct == "application/dash+xml":
		return true
	case ct != "" && ct != "application/octet-stream" && ct != "text/plain" && ct != "binary/octet-stream":
		return false
	}
	path := strings.ToLower(u.Path)
	return strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".m3u") || strings.HasSuffix(path, ".mpd")
}

func (p *Proxy) servePlaylist(w http.ResponseWriter, resp *http.Response, token string, u *url.URL) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylist+1))
	if err != nil {
		http.Error(w, "ODM could not read the playlist: "+err.Error(), http.StatusBadGateway)
		return
	}
	if len(body) > maxPlaylist {
		http.Error(w, "the playlist is too large", http.StatusBadGateway)
		return
	}
	// The address the server answered from, after redirects: what the
	// playlist's relative names are relative to.
	base := u
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL
	}
	mirror := func(ref string) string {
		t, err := base.Parse(ref)
		if err != nil || (t.Scheme != "http" && t.Scheme != "https") {
			return ref
		}
		return p.mirror(token, t)
	}
	ct := resp.Header.Get("Content-Type")
	var out []byte
	if bytes.Contains(body[:min(len(body), 512)], []byte("#EXTM3U")) {
		out = RewriteHLS(body, mirror)
		ct = "application/vnd.apple.mpegurl"
	} else {
		out = RewriteDASH(body, mirror)
		if ct == "" || strings.Contains(ct, "octet-stream") {
			ct = "application/dash+xml"
		}
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", fmt.Sprint(len(out)))
	w.WriteHeader(http.StatusOK)
	w.Write(out)
}

var hlsURI = regexp.MustCompile(`URI="([^"]*)"`)

// RewriteHLS gives every address of an HLS playlist (its segments, the
// playlists of a master, keys, maps, renditions) through mirror.
func RewriteHLS(body []byte, mirror func(string) string) []byte {
	lines := strings.Split(string(body), "\n")
	for i, line := range lines {
		t := strings.TrimRight(line, "\r")
		cr := t != line
		switch {
		case strings.TrimSpace(t) == "":
			continue
		case strings.HasPrefix(t, "#"):
			t = hlsURI.ReplaceAllStringFunc(t, func(m string) string {
				return `URI="` + mirror(hlsURI.FindStringSubmatch(m)[1]) + `"`
			})
		default:
			t = mirror(strings.TrimSpace(t))
		}
		if cr {
			t += "\r"
		}
		lines[i] = t
	}
	return []byte(strings.Join(lines, "\n"))
}

var (
	dashAttr    = regexp.MustCompile(`\b(media|initialization|sourceURL|index)="([^"]*)"`)
	dashBaseURL = regexp.MustCompile(`(<BaseURL[^>]*>)([^<]*)(</BaseURL>)`)
)

// RewriteDASH gives the full and root-relative addresses of a DASH
// manifest through mirror: BaseURL elements and the segment attributes. A
// relative one stays, as it resolves inside the proxy's folder already;
// templates ($Number$...) are left as they are around the address.
func RewriteDASH(body []byte, mirror func(string) string) []byte {
	fix := func(raw string) string {
		ref := strings.ReplaceAll(strings.TrimSpace(raw), "&amp;", "&")
		if !strings.HasPrefix(ref, "/") && !strings.HasPrefix(ref, "http://") && !strings.HasPrefix(ref, "https://") {
			return raw
		}
		// Keep the template's $...$ intact through the URL parser.
		m := mirror(strings.ReplaceAll(ref, "$", "%24"))
		return strings.ReplaceAll(strings.ReplaceAll(m, "%24", "$"), "&", "&amp;")
	}
	s := dashBaseURL.ReplaceAllStringFunc(string(body), func(m string) string {
		g := dashBaseURL.FindStringSubmatch(m)
		return g[1] + fix(g[2]) + g[3]
	})
	s = dashAttr.ReplaceAllStringFunc(s, func(m string) string {
		g := dashAttr.FindStringSubmatch(m)
		return g[1] + `="` + fix(g[2]) + `"`
	})
	return []byte(s)
}

// Shutdown stops the proxy, waiting for open reads up to ctx.
func (p *Proxy) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	srv := p.srv
	p.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Shutdown(ctx)
}
