package gui

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"odm/internal/engine"
	"odm/internal/media"
	"odm/internal/play"
	"odm/internal/tools"
)

// The player window: a video watched without downloading it, through the
// proxy of internal/play, in the page's <video> or a player on the
// computer.

// PlayInfo is what the player window shows. Src is the address the page
// plays, Kind how ("file", "hls" or "dash"); a video page's (Page) is
// read by yt-dlp first. Error says why it cannot be played here, when it
// cannot; Players can still be offered then. Download offers the window's
// Download button: not for a torrent's file, a download already.
type PlayInfo struct {
	Title    string        `json:"title"`
	Src      string        `json:"src"`
	Kind     string        `json:"kind"`
	Page     string        `json:"page"`
	Players  []play.Player `json:"players"`
	Error    string        `json:"error"`
	Download bool          `json:"download"`
	// Engine plays it: "mpv", drawn under the page (PlayerStart), or "web",
	// the page's own <video>. CanInstall offers to download mpv.
	Engine     string `json:"engine"`
	CanInstall bool   `json:"canInstall"`
	// Resume is where the video was left, in seconds; 0 plays it from the
	// start.
	Resume float64 `json:"resume"`
	// Files are the torrent's videos, for the next episode, and Subs its
	// subtitle files.
	Files []PlayFile `json:"files"`
	Subs  []PlayFile `json:"subs"`
}

// playing is one player window's video: what was asked for (an address,
// or a torrent download's file), and once it was read, where the proxy
// serves it.
type playing struct {
	opts  engine.AddOptions
	local *engine.TorrentPlay
	once  sync.Once
	src   play.Source
	addr  string
	err   error
}

const maxPlaying = 32 // player windows' videos remembered

// siteWait bounds yt-dlp's reading of a video page to play.
const siteWait = 2 * time.Minute

var (
	playMu    sync.Mutex
	playProxy *play.Proxy
)

// proxyFor is the proxy, made on first use, its requests sent as
// downloads' are (the Options' proxy) and kept off the local network for
// an address that is not on it.
func (s *Service) proxyFor() *play.Proxy {
	playMu.Lock()
	defer playMu.Unlock()
	if playProxy == nil {
		playProxy = play.New(func(manifest string) *http.Client {
			return engine.GuardLocal(s.mgr.HTTPClient(), manifest)
		})
	}
	return playProxy
}

// keepPlay stores a video to play for its window and returns the token
// the window asks with.
func (s *Service) keepPlay(o engine.AddOptions) string {
	return s.keep(&playing{opts: o})
}

func (s *Service) keep(p *playing) string {
	s.amu.Lock()
	defer s.amu.Unlock()
	if s.plays == nil {
		s.plays = map[string]*playing{}
	}
	s.seq++
	token := "v" + strconv.Itoa(s.seq)
	s.plays[token] = p
	s.playOrder = append(s.playOrder, token)
	for len(s.playOrder) > maxPlaying {
		delete(s.plays, s.playOrder[0])
		s.playOrder = s.playOrder[1:]
	}
	return token
}

func (s *Service) played(token string) *playing {
	s.amu.Lock()
	defer s.amu.Unlock()
	return s.plays[token]
}

// playTitle is a title to show for o: the file name it would get, read
// back (no extension, spaces for "_"), else the address's last part.
func playTitle(o engine.AddOptions) string {
	name := strings.TrimSpace(o.FileName)
	if name == "" {
		name = filepath.Base(strings.SplitN(strings.SplitN(o.URL, "?", 2)[0], "#", 2)[0])
	}
	if ext := filepath.Ext(name); ext != "" && len(ext) <= 5 {
		name = strings.TrimSuffix(name, ext)
	}
	return strings.TrimSpace(strings.ReplaceAll(name, "_", " "))
}

// sourceOf is the source o names: a video page is read by yt-dlp for the
// address a player plays.
func (s *Service) sourceOf(ctx context.Context, o engine.AddOptions) (play.Source, error) {
	src := play.Source{URL: o.URL, Headers: o.Headers, Kind: play.File, Title: playTitle(o)}
	switch {
	case o.Site != nil:
		src.Page = o.URL
		sp, err := s.mgr.PlaySite(ctx, o.URL)
		if err != nil {
			if errors.Is(err, engine.ErrNoYtDlp) {
				return src, errors.New("playing a video page needs yt-dlp; install it in Setup")
			}
			return src, err
		}
		if sp.Title != "" {
			src.Title = sp.Title
		}
		src.URL, src.Headers = sp.URL, sp.Headers
		if sp.Playlist {
			src.Kind = play.HLS
		}
	case o.Stream != nil:
		if o.Stream.Manifest != "" {
			src.URL = o.Stream.Manifest
		}
		switch o.Stream.Kind {
		case media.KindHLS:
			src.Kind = play.HLS
		case media.KindDASH:
			src.Kind = play.DASH
		}
	default:
		switch media.Detect("", o.URL, nil) {
		case media.KindHLS:
			src.Kind = play.HLS
		case media.KindDASH:
			src.Kind = play.DASH
		}
	}
	return src, nil
}

// resolve reads the video once: through yt-dlp for a page, then into the
// proxy.
func (s *Service) resolve(p *playing) {
	p.once.Do(func() {
		if p.local != nil {
			p.src = play.Source{Kind: play.File, Title: playTitle(engine.AddOptions{FileName: p.local.Name()}), Local: p.local}
			p.addr, p.err = s.proxyFor().Add(p.src)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), siteWait)
		defer cancel()
		p.src, p.err = s.sourceOf(ctx, p.opts)
		if p.err != nil {
			return
		}
		p.addr, p.err = s.proxyFor().Add(p.src)
	})
}

// PlayInfo is the player window's video, read on the first call (a video
// page through yt-dlp, which can take a while). web asks for it to play in
// the page even with mpv, which could not play it.
func (s *Service) PlayInfo(token string, web bool) PlayInfo {
	p := s.played(token)
	if p == nil {
		return PlayInfo{Error: "This video is no longer open. Play it again from the browser.", Players: []play.Player{}, Files: []PlayFile{}, Subs: []PlayFile{}}
	}
	info := PlayInfo{Players: play.Players(), Download: p.local == nil, Engine: "web", Resume: s.places().at(placeKey(p)),
		CanInstall: tools.Mpv().Supported() && s.tools() != nil, Files: []PlayFile{}, Subs: []PlayFile{}}
	if info.Players == nil {
		info.Players = []play.Player{}
	}
	if mpvProgram() != "" {
		info.CanInstall = false
		if !web {
			info.Engine = "mpv"
		}
	}
	if p.local != nil {
		info.Files, info.Subs = torrentLists(p.local)
	}
	if info.Engine == "mpv" && p.local == nil && p.opts.Site != nil && engine.YtDlpPath() != "" {
		// mpv reads the page itself: no need to have yt-dlp read it twice.
		info.Title, info.Page, info.Kind = playTitle(p.opts), p.opts.URL, string(play.File)
		return info
	}
	s.resolve(p)
	info.Title, info.Src, info.Kind, info.Page = p.src.Title, p.addr, string(p.src.Kind), p.src.Page
	if p.err != nil {
		info.Src = ""
		info.Error = p.err.Error()
	}
	return info
}

// PlayExternal opens the window's video in the player id, one of
// PlayInfo's Players. mpv is given a video page itself, which it reads
// with yt-dlp in its best quality.
func (s *Service) PlayExternal(token, id string) error {
	p := s.played(token)
	if p == nil {
		return errors.New("this video is no longer open")
	}
	s.resolve(p)
	for _, pl := range play.Players() {
		if pl.ID != id {
			continue
		}
		if p.err != nil && !(pl.ID == "mpv" && p.src.Page != "") {
			return p.err
		}
		return play.Open(pl, p.addr, p.src, engine.YtDlpPath())
	}
	return errors.New("that player is not installed")
}

// PlayDownload opens the New Download window for the window's video.
func (s *Service) PlayDownload(token string) error {
	p := s.played(token)
	if p == nil {
		return errors.New("this video is no longer open")
	}
	if p.local != nil {
		return errors.New("this video is downloading already")
	}
	w := s.opener()
	if w == nil {
		return errors.New("no window to open")
	}
	w.openAdd(s.keepPrefill(p.opts))
	return nil
}

// PlayOnTop keeps the player window above the others, or not.
func (s *Service) PlayOnTop(token string, on bool) {
	if w := s.opener(); w != nil {
		w.playerOnTop(token, on)
	}
}

// openPlay opens a player window for o.
func (s *Service) openPlay(o engine.AddOptions) {
	if w := s.opener(); w != nil {
		w.openPlayer(s.keepPlay(o))
	}
}

// Play opens the New Download window's address in the player window
// instead of downloading it: what the window checked of it (a playlist,
// a video page), with the browser's headers for it.
func (s *Service) Play(r CreateRequest) error {
	addr := strings.TrimSpace(r.URL)
	if addr == "" {
		return errNoAddress
	}
	if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		return errors.New("only an http or https address can be played")
	}
	if s.hasTorrentProbe(addr) || s.isTorrentAddress(addr) {
		return errors.New("choose the torrent's file to play in the list of its files")
	}
	pre := s.prefill(r.Token)
	fromBrowser := pre.URL != "" && addr == strings.TrimSpace(pre.URL)
	pr := s.probedFor(addr)
	if pr == nil {
		pr = unchecked(addr, pre, fromBrowser)
	}
	o := engine.AddOptions{URL: addr, Headers: handOffHeaders(pre, addr), FileName: engine.SanitizeName(r.FileName)}
	switch {
	case pr.live != nil:
		headers := map[string]string{}
		for k, v := range o.Headers {
			headers[k] = v
		}
		for k, v := range pr.live.Headers {
			headers[k] = v
		}
		o.Headers = headers
		o.Stream = &engine.StreamJob{Kind: pr.live.Kind, Manifest: pr.live.Manifest}
	case pr.site:
		o.Site = &engine.SiteJob{}
	case fromBrowser && pre.Site != nil:
		o.Site = &engine.SiteJob{}
	case pr.stream != nil:
		o.Stream = &engine.StreamJob{Kind: pr.stream.Kind, Manifest: addr}
	case pr.kind != "":
		o.Stream = &engine.StreamJob{Kind: pr.kind, Manifest: addr}
	case fromBrowser && pre.Stream != nil:
		j := *pre.Stream
		o.Stream = &j
	}
	s.openPlay(o)
	return nil
}

// PlayTorrent watches the file of index of the torrent download id while
// it downloads: a file left out is downloaded after all, and the download
// starts at once if it is not running.
func (s *Service) PlayTorrent(id string, index int) error {
	tp, err := s.mgr.PlayTorrent(id, index)
	if err != nil {
		return err
	}
	s.poke()
	w := s.opener()
	if w == nil {
		return errors.New("no window to open")
	}
	w.openPlayer(s.keep(&playing{local: tp}))
	return nil
}

// PlayNewTorrent adds the New Download window's torrent as a download that
// starts at once, with the file of index in it, and watches that file. The
// same torrent in the list already is played from there.
func (s *Service) PlayNewTorrent(r CreateRequest, index int) error {
	addr := strings.TrimSpace(r.URL)
	if !s.hasTorrentProbe(addr) && !s.isTorrentAddress(addr) {
		return errors.New("this is not a torrent")
	}
	r.Start = true
	skip := r.Skip[:0:0]
	for _, i := range r.Skip {
		if i != index {
			skip = append(skip, i)
		}
	}
	r.Skip = skip
	res, err := s.Create(r)
	if err != nil {
		return err
	}
	id := res.ID
	if id == "" && res.Duplicate != nil {
		id = res.Duplicate.ID
	}
	if id == "" {
		return errors.New("the torrent could not be added")
	}
	return s.PlayTorrent(id, index)
}
