package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"odm/internal/engine"
	"odm/internal/ipc"
	"odm/internal/media"
	"odm/internal/osutil"
)

//go:embed web
var webFS embed.FS

// Server exposes the manager over a small JSON/SSE API plus the web UI.
type Server struct {
	mgr *engine.Manager

	// OnShow, when set, brings the desktop window forward; a second ODM
	// launch calls it over the control socket instead of starting twice.
	OnShow func()
	// OnPrompt, when set, shows the New Download window for a download the
	// browser handed over, instead of adding it directly. It reports whether
	// it took the request.
	OnPrompt func(engine.AddOptions) bool
	// OnPlay, when set, plays a video without downloading it (a request
	// with "play"); it reports whether it took it.
	OnPlay func(engine.AddOptions) bool
	// OnBrowser, when set, is told the browser named in a request the
	// native host relayed (ipc.BrowserHeader).
	OnBrowser func(browser string)

	mu   sync.Mutex
	subs map[chan []byte]struct{}
}

// New builds a server for the given manager.
func New(mgr *engine.Manager) *Server {
	return &Server{mgr: mgr, subs: map[chan []byte]struct{}{}}
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/config", s.handleConfig)
	mux.HandleFunc("GET /api/settings", s.handleConfig)
	mux.HandleFunc("PUT /api/settings", s.handlePutSettings)
	mux.HandleFunc("PATCH /api/settings", s.handlePutSettings)
	mux.HandleFunc("GET /api/downloads", s.handleList)
	mux.HandleFunc("POST /api/downloads", s.handleAdd)
	mux.HandleFunc("POST /api/torrents", s.handleUpload)
	mux.HandleFunc("GET /api/probe", s.handleProbe)
	mux.HandleFunc("POST /api/probe/stream", s.handleProbeStream)
	mux.HandleFunc("POST /api/probe/site", s.handleProbeSite)
	mux.HandleFunc("GET /api/downloads/{id}", s.handleGet)
	mux.HandleFunc("POST /api/downloads/{id}/{action}", s.handleAction)
	mux.HandleFunc("POST /api/downloads/{id}/limit", s.handleLimit)
	mux.HandleFunc("POST /api/downloads/{id}/options", s.handleOptions)
	mux.HandleFunc("GET /api/downloads/{id}/files", s.handleFiles)
	mux.HandleFunc("POST /api/downloads/{id}/files", s.handleSetFiles)
	mux.HandleFunc("POST /api/downloads/{id}/seed", s.handleSeed)
	mux.HandleFunc("DELETE /api/downloads/{id}", s.handleDelete)
	mux.HandleFunc("POST /api/actions/{action}", s.handleBatch)
	mux.HandleFunc("POST /api/queues/{name}/{action}", s.handleQueue)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	mux.HandleFunc("POST /api/show", func(w http.ResponseWriter, _ *http.Request) {
		if s.OnShow == nil {
			http.Error(w, "no window to show", http.StatusNotFound)
			return
		}
		s.OnShow()
		w.WriteHeader(http.StatusNoContent)
	})

	sub, err := fs.Sub(webFS, "web")
	if err == nil {
		mux.Handle("GET /", noStore(http.FileServer(http.FS(sub))))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b := r.Header.Get(ipc.BrowserHeader); b != "" && s.OnBrowser != nil {
			s.OnBrowser(b)
		}
		mux.ServeHTTP(w, r)
	})
}

// noStore stops the WebView2/browser from caching the embedded assets, so a
// rebuilt binary always shows the current UI.
func noStore(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("Expires", "0")
		h.ServeHTTP(w, r)
	})
}

// Broadcast pushes the current list to every SSE subscriber. It never blocks.
func (s *Server) Broadcast() {
	msg, err := json.Marshal(s.mgr.List())
	if err != nil {
		return
	}
	s.mu.Lock()
	subs := make([]chan []byte, 0, len(s.subs))
	for ch := range s.subs {
		subs = append(subs, ch)
	}
	s.mu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (s *Server) handleConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		engine.Settings
		CategoryList []string `json:"category_list"`
	}{Settings: s.mgr.Settings(), CategoryList: engine.Categories()})
}

// handlePutSettings applies the body over the current settings, so a field
// it leaves out keeps its value (a map in it adds or replaces entries). The
// web UI's Options sends a handful of fields; decoded into empty settings,
// they wiped the queues, schedules, logins, proxy and category folders.
func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	next := s.mgr.Settings()
	if err := json.NewDecoder(r.Body).Decode(&next); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	applied := s.mgr.UpdateSettings(next)
	s.Broadcast()
	writeJSON(w, http.StatusOK, applied)
}

func (s *Server) handleList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.mgr.List())
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	info, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, info)
}

type addRequest struct {
	URL          string            `json:"url"`
	Dir          string            `json:"dir"`
	Connections  int               `json:"connections"`
	Headers      map[string]string `json:"headers"`
	SpeedLimit   int64             `json:"speed_limit"`
	Start        *bool             `json:"start"`
	OpenWhenDone bool              `json:"open_when_done"`
	Category     string            `json:"category"`
	FileName     string            `json:"file_name"`
	Queue        string            `json:"queue"`
	Description  string            `json:"description"`
	// Checksum is the hash the file must have: "sha256:<hex>", sha1,
	// sha512, md5, or the hex alone.
	Checksum string `json:"checksum"`
	// Convert "hevc" converts the finished video to H.265 in MP4; empty
	// keeps it as it comes.
	Convert string `json:"convert"`
	// Prompt marks a request a person started in the browser: the desktop
	// UI may confirm it in the New Download window (202) rather than add it.
	Prompt bool `json:"prompt"`
	// Play asks for the video to be played without downloading it, in the
	// desktop UI's player window (Server.OnPlay).
	Play bool `json:"play"`
	// Stream ("hls" or "dash") makes URL a playlist to download segment
	// by segment instead of a file; "http-live" makes it a live stream
	// sent as one endless response, recorded until stopped.
	Stream string `json:"stream"`
	// Quality is the label of one of the stream's qualities, as
	// POST /api/probe/stream lists them. Empty: the best.
	Quality string `json:"quality"`
	// Page is the video site's page a live stream's playlist was found
	// on by yt-dlp, which is asked again when the playlist expires.
	Page string `json:"page"`
	// Site makes URL a video site's page (YouTube…) that yt-dlp
	// downloads; Format is yt-dlp's format selector, as
	// POST /api/probe/site lists them (empty: its best), and Estimate the
	// expected size in bytes.
	Site     bool   `json:"site"`
	Format   string `json:"format"`
	Estimate int64  `json:"estimate"`
	// SiteCookies are the video site page's cookies (URL's, or Page's),
	// from the browser extension: kept for yt-dlp when the Options say to
	// sign in with them, never saved.
	SiteCookies []engine.BrowserCookie `json:"site_cookies"`
	// Torrent makes URL, the address of a .torrent file, a torrent. A
	// magnet link is one without it. TorrentLink says URL is a .torrent
	// file (the browser saw its type): a torrent too, unless the Options
	// say to download such files as they are, as an address that ends in
	// .torrent.
	Torrent     bool `json:"torrent"`
	TorrentLink bool `json:"torrent_link"`
	// Check marks a download the browser has started and holds while ODM
	// answers: ODM tries the address first, and refuses it (409) when it
	// cannot fetch it, so that the browser goes on with its own.
	Check bool `json:"check"`
}

// handOffCheck bounds that try, well within the native host's wait.
var handOffCheck = 6 * time.Second

func (s *Server) handleAdd(w http.ResponseWriter, r *http.Request) {
	var req addRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.URL = strings.TrimSpace(req.URL)
	if req.URL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url is required"})
		return
	}
	sum, err := engine.ParseChecksum(req.Checksum)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Convert != "" && req.Convert != engine.ConvertHEVC {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "convert must be hevc or empty"})
		return
	}
	if len(req.SiteCookies) > 0 {
		page := req.URL
		if req.Page != "" {
			page = req.Page
		}
		s.mgr.SetSiteCookies(page, req.SiteCookies)
	}
	start := true
	if req.Start != nil {
		start = *req.Start
	}
	opts := engine.AddOptions{
		URL: req.URL, Dir: req.Dir, Connections: req.Connections, Headers: req.Headers,
		SpeedLimit: req.SpeedLimit, Start: start, OpenWhenDone: req.OpenWhenDone,
		Category:    strings.TrimSpace(req.Category),
		FileName:    engine.SanitizeName(req.FileName),
		Queue:       strings.TrimSpace(req.Queue),
		Description: strings.TrimSpace(req.Description),
		Checksum:    sum,
		Convert:     req.Convert,
	}
	if req.Stream != "" {
		k := media.Kind(req.Stream)
		if k != media.KindHLS && k != media.KindDASH && k != media.KindHTTPLive {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "stream must be hls, dash or http-live"})
			return
		}
		opts.Stream = &engine.StreamJob{Kind: k, Manifest: req.URL, Live: k == media.KindHTTPLive}
		opts.StreamQuality = req.Quality
		if p := strings.TrimSpace(req.Page); strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
			opts.Stream.Page = p
		}
	}
	if req.Site {
		if opts.Stream != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a download is a stream or a site page, not both"})
			return
		}
		if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a site page must be an http(s) address"})
			return
		}
		opts.Site = &engine.SiteJob{Format: strings.TrimSpace(req.Format), Estimate: req.Estimate}
	}
	link := (req.TorrentLink || engine.IsTorrentFile(req.URL)) && !s.mgr.Settings().Torrent.NoTorrentLinks
	if req.Torrent || engine.IsMagnet(req.URL) || link && opts.Stream == nil && opts.Site == nil {
		if opts.Stream != nil || opts.Site != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a torrent is not a stream or a site page"})
			return
		}
		opts.Torrent = &engine.TorrentJob{}
	}
	if req.Play {
		switch {
		case opts.Torrent != nil:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a torrent cannot be played without downloading it"})
		case s.OnPlay == nil || !s.OnPlay(opts):
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "this ODM has no player window"})
		default:
			writeJSON(w, http.StatusAccepted, map[string]bool{"playing": true})
		}
		return
	}
	// The browser's own request for this file was answered. A server that
	// refuses ODM the same address (a file host's free link works once, and
	// that request used it; a session only the browser has; a link that
	// expired meanwhile) would fail it in ODM after the browser's copy was
	// cancelled, and neither would download it. Refused, the browser keeps
	// its download instead.
	if req.Check && opts.Stream == nil && opts.Site == nil && opts.Torrent == nil {
		ctx, cancel := context.WithTimeout(r.Context(), handOffCheck)
		_, err := s.mgr.Probe(ctx, req.URL, req.Headers)
		cancel()
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "ODM cannot download it: " + err.Error()})
			return
		}
	}
	if req.Prompt && s.OnPrompt != nil && !s.mgr.Settings().NoStartDialog && s.OnPrompt(opts) {
		// The person decides in the window (it also handles duplicates).
		writeJSON(w, http.StatusAccepted, map[string]bool{"prompted": true})
		return
	}
	if opts.Stream != nil && opts.Stream.Kind != media.KindHTTPLive && req.Quality != "" {
		s.pinQuality(r.Context(), &opts, req.Quality)
	}
	// Requests here come from the browser relay or scripts, so the
	// duplicate policy for automatic adds applies.
	info, added := s.mgr.AddAuto(opts)
	s.Broadcast()
	status := http.StatusCreated
	if !added {
		status = http.StatusOK // already in the list; info is the existing entry
	}
	writeJSON(w, status, info)
}

// handleUpload adds a torrent from a .torrent file sent in the form field
// "torrent" (multipart/form-data), as the web UI's New Download sends one
// picked on another computer. The fields of POST /api/downloads that a
// torrent takes come along: dir, file_name (the torrent's name), category
// (left empty, the torrent's largest file says), queue, description and
// start ("false" adds it stopped).
func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	// Room for the form's other fields too.
	r.Body = http.MaxBytesReader(w, r.Body, engine.MaxTorrentFile+1<<20)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "send the .torrent file as multipart/form-data, at most 16 MB: " + err.Error()})
		return
	}
	defer r.MultipartForm.RemoveAll()
	f, hdr, err := r.FormFile("torrent")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the .torrent file goes in the field torrent"})
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, engine.MaxTorrentFile+1))
	f.Close()
	switch {
	case err != nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	case len(data) > engine.MaxTorrentFile:
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the .torrent file is too large"})
		return
	case len(data) == 0 || data[0] != 'd':
		// A .torrent is a bencoded dictionary.
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "not a .torrent file"})
		return
	}
	tmp, err := os.CreateTemp("", "odm-*.torrent")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// The download's address is the file's name: what it came from, for
	// the list. It keeps its own copy of the file (Create).
	name := engine.SanitizeName(filepath.Base(strings.ReplaceAll(hdr.Filename, "\\", "/")))
	if name == "" {
		name = "torrent"
	}
	if !engine.IsTorrentFile(name) {
		name += ".torrent"
	}
	opts := engine.AddOptions{
		URL:         name,
		Dir:         strings.TrimSpace(r.FormValue("dir")),
		Category:    strings.TrimSpace(r.FormValue("category")),
		Queue:       strings.TrimSpace(r.FormValue("queue")),
		Description: strings.TrimSpace(r.FormValue("description")),
		Start:       r.FormValue("start") != "false",
		Torrent:     &engine.TorrentJob{Name: engine.SanitizeName(r.FormValue("file_name"))},
		TorrentFile: tmp.Name(),
	}
	// The same torrent in the list, by its info hash, is answered as a
	// duplicate address is (200). Two files of one name are not the same.
	again := s.mgr.Settings().DuplicateAuto == engine.DuplicateAgain
	if existing, free, dup := s.mgr.FindTorrent(opts); dup && (!again || !free) {
		writeJSON(w, http.StatusOK, existing)
		return
	}
	info := s.mgr.Create(opts)
	s.Broadcast()
	writeJSON(w, http.StatusCreated, info)
}

// torrentFile is a file of a torrent download, as GET
// /api/downloads/{id}/files lists them: Index names it to
// POST /api/downloads/{id}/files, Priority is 0 when it is left out.
type torrentFile struct {
	Index    int    `json:"index"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Done     int64  `json:"done"`
	Priority int    `json:"priority"`
}

// handleFiles lists a torrent's files, once its metadata is in.
func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	info, ok := s.mgr.Get(id)
	tj, isTorrent := s.mgr.Torrent(id)
	if !ok || !isTorrent {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not a torrent"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	det, live := s.mgr.TorrentDetail(ctx, id)
	out := []torrentFile{}
	for i, f := range tj.Files {
		if f.Pad {
			continue
		}
		tf := torrentFile{Index: i, Path: f.Name, Size: f.Size, Priority: f.Prio()}
		if tf.Path == "" {
			tf.Path = f.Path
		}
		switch {
		case live && i < len(det.FileDone):
			tf.Done = det.FileDone[i]
		case info.Status == engine.StatusComplete && !f.Skip:
			tf.Done = f.Size
		}
		out = append(out, tf)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleSetFiles changes which files of a torrent download and how soon:
// {"priorities": {"<index>": 0 to leave it out, 1 low, 4 normal or 7 high}}.
func (s *Server) handleSetFiles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Priorities map[int]int `json:"priorities"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	id := r.PathValue("id")
	if _, ok := s.mgr.Get(id); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err := s.mgr.SetTorrentFiles(id, body.Priorities); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.Broadcast()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleSeed gives a torrent its own seeding target: {"mode": "" (until
// "ratio" percent or "minutes"), "never" or "forever"}; {"mode": "options"}
// follows the Options again.
func (s *Server) handleSeed(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode    string `json:"mode"`
		Ratio   int    `json:"ratio"`
		Minutes int    `json:"minutes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	id := r.PathValue("id")
	if _, ok := s.mgr.Get(id); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	var own *engine.TorrentSeed
	if body.Mode != "options" {
		own = &engine.TorrentSeed{Mode: body.Mode, Ratio: body.Ratio, Minutes: body.Minutes}
	}
	if err := s.mgr.SetTorrentSeed(id, own); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.Broadcast()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// pinQuality makes a stream download the quality labelled label. When the
// playlist cannot be read now or no longer has it, the download keeps
// picking the best quality itself when it runs.
func (s *Server) pinQuality(ctx context.Context, opts *engine.AddOptions, label string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c, err := s.mgr.ProbeStream(ctx, opts.URL, opts.Headers)
	if err != nil {
		return
	}
	if q := c.Quality(label); q >= 0 {
		if job, err := c.Job(opts.URL, q, 0); err == nil {
			job.Page = opts.Stream.Page
			opts.Stream = &job
		}
	}
}

// streamInfo is a playlist's qualities as POST /api/probe/stream lists
// them; labels are what a download's "quality" names.
type streamInfo struct {
	Kind      string          `json:"kind"`
	Single    bool            `json:"single,omitempty"`
	Live      bool            `json:"live,omitempty"`
	Note      string          `json:"note,omitempty"`
	Qualities []streamQuality `json:"qualities"`
}

type streamQuality struct {
	Label    string   `json:"label"`
	Estimate int64    `json:"estimate,omitempty"`
	Audios   []string `json:"audios,omitempty"`
}

// handleProbeStream reads an HLS or DASH playlist with the headers given
// (the browser's cookies, for one) and lists its qualities, so the browser
// extension can offer them before anything is added. A playlist that can
// never be downloaded (DRM, not a playlist) answers 422 with "refused".
func (s *Server) handleProbeStream(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.URL = strings.TrimSpace(req.URL)
	if req.URL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	c, err := s.mgr.ProbeStream(ctx, req.URL, req.Headers)
	if errors.Is(err, engine.ErrStreamRefused) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "refused": true})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, newStreamInfo(c))
}

func newStreamInfo(c *engine.StreamChoices) streamInfo {
	out := streamInfo{Kind: string(c.Kind), Single: c.Single, Live: c.Live, Note: c.Note, Qualities: []streamQuality{}}
	for _, q := range c.Qualities {
		sq := streamQuality{Label: q.Label, Estimate: q.Estimate}
		for _, a := range q.Audios {
			sq.Audios = append(sq.Audios, a.Label)
		}
		out.Qualities = append(out.Qualities, sq)
	}
	return out
}

// handleProbeSite asks yt-dlp what a video site's page offers, for the
// browser extension's menu. Without yt-dlp it answers 503 with "missing";
// a page it can never download (a live stream) 422 with "refused".
func (s *Server) handleProbeSite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
		// Cookies are the page's, from the browser extension: kept for
		// yt-dlp when the Options say to sign in with them.
		Cookies []engine.BrowserCookie `json:"cookies"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req.URL = strings.TrimSpace(req.URL)
	if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "an http(s) page address is required"})
		return
	}
	s.mgr.SetSiteCookies(req.URL, req.Cookies)
	// Room for ODM to download yt-dlp first, when it may.
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	c, err := s.mgr.ProbeSite(ctx, req.URL)
	switch {
	case errors.Is(err, engine.ErrNoYtDlp):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error(), "missing": true})
		return
	case errors.Is(err, engine.ErrStreamRefused):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "refused": true})
		return
	case err != nil:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if c.Live {
		// A broadcast: ODM records it itself, and lists a playlist's
		// qualities as for any stream ("stream", when it reads). An
		// endless response has one quality and is not read before.
		out := map[string]any{"title": c.Title, "live": true, "kind": c.Kind, "manifest": c.Manifest, "headers": c.Headers}
		if c.Kind != media.KindHTTPLive {
			if sc, err := s.mgr.ProbeStream(ctx, c.Manifest, c.Headers); err == nil {
				out["stream"] = newStreamInfo(sc)
			}
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"title": c.Title, "qualities": c.Qualities})
}

// handleProbe inspects a URL so the Add dialog can show size and file name.
func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("url"))
	if raw == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	p, err := s.mgr.Probe(ctx, raw, nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"final_url": p.FinalURL, "file_name": p.FileName, "total": p.Total,
		"range_ok": p.RangeOK, "content_type": p.ContentType,
		"category": engine.Category(p.FileName),
	})
}

func (s *Server) handleLimit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SpeedLimit int64 `json:"speed_limit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !s.mgr.SetSpeedLimit(r.PathValue("id"), body.SpeedLimit) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	s.Broadcast()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleOptions(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OpenWhenDone bool `json:"open_when_done"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !s.mgr.SetOpenWhenDone(r.PathValue("id"), body.OpenWhenDone) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	s.Broadcast()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	id, action := r.PathValue("id"), r.PathValue("action")
	switch action {
	case "pause":
		if !s.mgr.Pause(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
	case "resume", "retry":
		if !s.mgr.Resume(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
	case "stop-seeding":
		if !s.mgr.StopSeeding(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not a torrent that is seeding"})
			return
		}
	case "open", "reveal":
		path, ok := s.mgr.Path(id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		var err error
		if action == "open" {
			err = osutil.Open(path)
		} else {
			err = osutil.Reveal(path)
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown action"})
		return
	}
	s.Broadcast()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleBatch(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue("action") {
	case "pause-all":
		s.mgr.PauseAll()
	case "stop-all":
		s.mgr.StopAll()
	case "resume-all":
		s.mgr.ResumeAll()
	case "clear-completed":
		s.mgr.ClearCompleted()
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown action"})
		return
	}
	s.Broadcast()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleQueue starts or stops a queue; the name "*" means every queue.
func (s *Server) handleQueue(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	switch r.PathValue("action") {
	case "start":
		s.mgr.StartQueue(name)
	case "stop":
		s.mgr.StopQueue(name)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown action"})
		return
	}
	s.Broadcast()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	withFile := r.URL.Query().Get("file") == "true"
	if !s.mgr.RemoveWithFile(r.PathValue("id"), withFile) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	s.Broadcast()
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := make(chan []byte, 1)
	s.addSub(ch)
	defer s.removeSub(ch)

	if msg, err := json.Marshal(s.mgr.List()); err == nil {
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write(msg)
		_, _ = w.Write([]byte("\n\n"))
		fl.Flush()
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			_, _ = w.Write([]byte("data: "))
			_, _ = w.Write(msg)
			_, _ = w.Write([]byte("\n\n"))
			fl.Flush()
		}
	}
}

func (s *Server) addSub(ch chan []byte) {
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
}

func (s *Server) removeSub(ch chan []byte) {
	s.mu.Lock()
	delete(s.subs, ch)
	s.mu.Unlock()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
