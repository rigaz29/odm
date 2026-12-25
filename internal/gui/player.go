package gui

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"odm/internal/engine"
	"odm/internal/mpv"
	"odm/internal/play"
	"odm/internal/tools"
)

// The player window's mpv (internal/mpv): it draws the video under the
// page, which has the controls. Without mpv, and where it does not run
// (Linux, macOS), the page plays in its own <video>.

// PlayerEvent carries a PlayerState to the player windows.
const PlayerEvent = "odm:player"

// PlayerTrack is a video, audio or subtitle track.
type PlayerTrack struct {
	ID       int    `json:"id"`
	Type     string `json:"type"` // "video", "audio" or "sub"
	Title    string `json:"title"`
	Lang     string `json:"lang"`
	Codec    string `json:"codec"`
	Channels int    `json:"channels"`
	Height   int    `json:"height"`
	Bitrate  int64  `json:"bitrate"` // an HLS stream's, in bit/s
	Selected bool   `json:"selected"`
}

// readTracks reads mpv's track list; a cover picture is no track to
// choose.
func readTracks(data []byte) []PlayerTrack {
	var list []struct {
		PlayerTrack
		Channels int   `json:"demux-channel-count"`
		Height   int   `json:"demux-h"`
		Bitrate  int64 `json:"hls-bitrate"`
		Image    bool  `json:"image"`
	}
	_ = json.Unmarshal(data, &list)
	out := []PlayerTrack{}
	for _, t := range list {
		if t.Image {
			continue
		}
		pt := t.PlayerTrack
		pt.Channels, pt.Height, pt.Bitrate = t.Channels, t.Height, t.Bitrate
		out = append(out, pt)
	}
	return out
}

// PlayerState is what mpv is doing, for the window of Token.
type PlayerState struct {
	Token    string        `json:"token"`
	Loaded   bool          `json:"loaded"` // the video is open
	Ended    bool          `json:"ended"`  // it played to its end
	Closed   bool          `json:"closed"` // mpv itself ended
	Error    string        `json:"error"`
	Title    string        `json:"title"`
	Paused   bool          `json:"paused"`
	Waiting  bool          `json:"waiting"` // for data
	Time     float64       `json:"time"`
	Duration float64       `json:"duration"`
	Buffered float64       `json:"buffered"` // up to this time
	Volume   float64       `json:"volume"`
	Muted    bool          `json:"muted"`
	Speed    float64       `json:"speed"`
	SubDelay float64       `json:"subDelay"`
	SubScale float64       `json:"subScale"`
	Aspect   string        `json:"aspect"`
	Tracks   []PlayerTrack `json:"tracks"`
}

// observed are the properties PlayerState is made of.
var observed = []string{"pause", "time-pos", "duration", "demuxer-cache-time", "volume", "mute", "speed", "sub-delay",
	"sub-scale", "track-list", "paused-for-cache", "seeking", "eof-reached", "media-title"}

// player is one window's mpv.
type player struct {
	token string
	mpv   *mpv.Player

	mu             sync.Mutex
	st             PlayerState
	cache, seeking bool
	dirty          bool
	saved          time.Time
	closed         chan struct{}
}

// playStep is how often the page is told of a change, and playSave how
// often the place in the video is saved.
const (
	playStep = 100 * time.Millisecond
	playSave = 10 * time.Second
)

// mpvProgram is the mpv for the player window: ODM's own, else one
// installed on the computer; "" where the window plays by itself.
func mpvProgram() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	if p := tools.Find(tools.Mpv().Files[0]); p != "" {
		return p
	}
	for _, p := range play.Players() {
		if p.ID == "mpv" {
			return p.Path
		}
	}
	return ""
}

// mpvStatus is mpv's ToolStatus: only ODM's own copy.
func (s *Service) mpvStatus() ToolStatus {
	bin := tools.Find(tools.Mpv().Files[0])
	if bin == "" {
		return ToolStatus{State: "missing"}
	}
	out := ToolStatus{State: "found", Path: bin}
	if k := s.tools(); k != nil {
		out.Version = strings.TrimPrefix(k.Installer.Installed(tools.Mpv()), "v")
	}
	return out
}

func (s *Service) playerOf(token string) *player {
	s.amu.Lock()
	defer s.amu.Unlock()
	return s.players[token]
}

var errNoPlayer = errors.New("the player is not running")

// PlayerStart plays the window's video in mpv, starting it first. Its
// state then comes as PlayerEvent events.
func (s *Service) PlayerStart(token string) error {
	p := s.played(token)
	if p == nil {
		return errors.New("this video is no longer open")
	}
	address := ""
	yt := engine.YtDlpPath()
	if p.local == nil && p.opts.Site != nil && yt != "" {
		address = p.opts.URL // mpv reads the page itself, in its best quality
	} else {
		s.resolve(p)
		if p.err != nil {
			return p.err
		}
		address = p.addr
	}
	pl := s.playerOf(token)
	if pl == nil {
		var err error
		if pl, err = s.startPlayer(token, yt); err != nil {
			return err
		}
	}
	pl.mu.Lock()
	pl.st.Loaded, pl.st.Ended, pl.st.Error, pl.st.Title = false, false, "", ""
	pl.st.Time, pl.st.Duration, pl.st.Buffered, pl.st.Tracks = 0, 0, 0, []PlayerTrack{}
	pl.saved = time.Now()
	pl.dirty = true
	pl.mu.Unlock()
	// The place it was left at, set before the file opens so that a
	// torrent does not fetch its start first.
	start := "none"
	if at := s.places().at(placeKey(p)); at > 0 {
		start = strconv.FormatFloat(at, 'f', 1, 64)
	}
	if err := pl.mpv.Set("start", start); err != nil {
		return err
	}
	if err := pl.mpv.Set("pause", false); err != nil {
		return err
	}
	_, err := pl.mpv.Command("loadfile", address, "replace")
	return err
}

func (s *Service) startPlayer(token, yt string) (*player, error) {
	bin := mpvProgram()
	if bin == "" {
		return nil, errors.New("mpv is not installed")
	}
	w := s.opener()
	if w == nil {
		return nil, errors.New("no window to play in")
	}
	host, err := w.playerSurface(token)
	if err != nil {
		return nil, err
	}
	look := s.places().look()
	pl := &player{token: token, closed: make(chan struct{})}
	pl.st = PlayerState{Token: token, Volume: look.Volume, Speed: 1, SubScale: look.SubScale, Aspect: "", Tracks: []PlayerTrack{}}
	more := []string{"--volume=" + strconv.FormatFloat(look.Volume, 'f', 0, 64), "--sub-scale=" + strconv.FormatFloat(look.SubScale, 'f', 2, 64)}
	if s.Appearance().Language == "id" {
		more = append(more, "--slang=id,ind")
	}
	pl.mpv, err = mpv.Start(context.Background(), mpv.Options{Program: bin, Window: host, YtDlp: yt, Args: more,
		OnEvent: pl.event, OnExit: func() {
			pl.mu.Lock()
			pl.st.Closed, pl.dirty = true, true
			pl.mu.Unlock()
			close(pl.closed)
		}})
	if err != nil {
		return nil, err
	}
	if err := pl.mpv.Observe(observed...); err != nil {
		pl.mpv.Close()
		return nil, err
	}
	s.amu.Lock()
	if s.players == nil {
		s.players = map[string]*player{}
	}
	s.players[token] = pl
	s.amu.Unlock()
	go s.followPlayer(pl)
	return pl, nil
}

// event takes one of mpv's events into the state.
func (pl *player) event(e mpv.Event) {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	st := &pl.st
	pl.dirty = true
	number := func(to *float64) {
		var v float64
		if json.Unmarshal(e.Data, &v) == nil && string(e.Data) != "null" {
			*to = v
		}
	}
	truth := func() bool { return string(e.Data) == "true" }
	switch e.Event {
	case "file-loaded":
		st.Loaded = true
	case "end-file":
		if e.Reason == "error" {
			st.Error = e.FileError
			if st.Error == "" {
				st.Error = "unknown error"
			}
		}
	case "property-change":
		switch e.Name {
		case "pause":
			st.Paused = truth()
		case "time-pos":
			number(&st.Time)
		case "duration":
			number(&st.Duration)
		case "demuxer-cache-time":
			number(&st.Buffered)
		case "volume":
			number(&st.Volume)
		case "mute":
			st.Muted = truth()
		case "speed":
			number(&st.Speed)
		case "sub-delay":
			number(&st.SubDelay)
		case "sub-scale":
			number(&st.SubScale)
		case "track-list":
			st.Tracks = readTracks(e.Data)
		case "paused-for-cache":
			pl.cache = truth()
		case "seeking":
			pl.seeking = truth()
		case "eof-reached":
			st.Ended = truth()
		case "media-title":
			var title string
			_ = json.Unmarshal(e.Data, &title)
			st.Title = title
		}
		st.Waiting = pl.cache || pl.seeking
	}
}

// followPlayer sends the page mpv's state as it changes and saves the
// place in the video, until mpv ends.
func (s *Service) followPlayer(pl *player) {
	tick := time.NewTicker(playStep)
	defer tick.Stop()
	for {
		last := false
		select {
		case <-pl.closed:
			last = true
		case <-tick.C:
		}
		pl.mu.Lock()
		st, dirty := pl.st, pl.dirty
		pl.dirty = false
		save := st.Loaded && (last || time.Since(pl.saved) > playSave)
		if save {
			pl.saved = time.Now()
		}
		pl.mu.Unlock()
		if save {
			s.PlayProgress(pl.token, st.Time, st.Duration)
		}
		if last {
			s.amu.Lock()
			if s.players[pl.token] == pl {
				delete(s.players, pl.token)
			}
			s.amu.Unlock()
		}
		if dirty {
			s.tellPlayer(st)
		}
		if last {
			return
		}
	}
}

func (s *Service) tellPlayer(st PlayerState) {
	s.mu.Lock()
	emit := s.emit
	s.mu.Unlock()
	if emit != nil {
		emit(PlayerEvent, st)
	}
}

// closePlayer ends the window's mpv: the window is closing.
func (s *Service) closePlayer(token string) {
	if pl := s.playerOf(token); pl != nil {
		pl.mpv.Close()
	}
}

// closePlayers ends every mpv as ODM quits.
func (s *Service) closePlayers() {
	s.amu.Lock()
	list := make([]*player, 0, len(s.players))
	for _, pl := range s.players {
		list = append(list, pl)
	}
	s.amu.Unlock()
	for _, pl := range list {
		pl.mpv.Close()
	}
}

// settable are the properties the page may set.
var settable = []string{"pause", "volume", "mute", "speed", "aid", "sid", "vid", "sub-delay", "sub-scale", "audio-delay", "video-aspect-override"}

// PlayerSet sets one of mpv's properties: a track by its id or "no", a
// volume in percent, a delay in seconds.
func (s *Service) PlayerSet(token, name string, value any) error {
	pl := s.playerOf(token)
	if pl == nil {
		return errNoPlayer
	}
	if !slices.Contains(settable, name) {
		return errors.New("the player has no setting " + name)
	}
	if err := pl.mpv.Set(name, value); err != nil {
		return err
	}
	if n, ok := value.(float64); ok && (name == "volume" || name == "sub-scale") {
		s.places().setLook(name, n)
	}
	if text, ok := value.(string); ok && name == "video-aspect-override" {
		pl.mu.Lock()
		pl.st.Aspect, pl.dirty = text, true
		pl.mu.Unlock()
	}
	return nil
}

// PlayerSeek goes to seconds in the video, or that far from the place it
// is at. Dragging along the bar asks for the nearest keyframe (exact
// false), which is quicker.
func (s *Service) PlayerSeek(token string, seconds float64, relative, exact bool) error {
	pl := s.playerOf(token)
	if pl == nil {
		return errNoPlayer
	}
	how := "absolute"
	if relative {
		how = "relative"
	}
	if exact {
		how += "+exact"
	} else {
		how += "+keyframes"
	}
	_, err := pl.mpv.Command("seek", seconds, how)
	return err
}

// PlayerOpenSub asks for a subtitle file and shows it.
func (s *Service) PlayerOpenSub(token string) error {
	pl, w := s.playerOf(token), s.opener()
	if pl == nil || w == nil {
		return errNoPlayer
	}
	path := w.pickOpen("Subtitles", "*.srt;*.ass;*.ssa;*.vtt;*.sub;*.sup")
	if path == "" {
		return nil
	}
	_, err := pl.mpv.Command("sub-add", path, "select")
	return err
}

// PlayerTorrentSub shows a subtitle file of the torrent, fetched first if
// it is not in yet.
func (s *Service) PlayerTorrentSub(token string, index int) error {
	pl, p := s.playerOf(token), s.played(token)
	if pl == nil || p == nil || p.local == nil {
		return errNoPlayer
	}
	tp, err := s.mgr.PlayTorrent(p.local.ID(), index)
	if err != nil {
		return err
	}
	addr, err := s.proxyFor().Add(play.Source{Kind: play.File, Local: tp})
	if err != nil {
		return err
	}
	_, err = pl.mpv.Command("sub-add", addr, "select", tp.Name())
	return err
}

// PlayFile is a file of the torrent being watched.
type PlayFile struct {
	Index   int    `json:"index"`
	Name    string `json:"name"`
	Current bool   `json:"current"`
}

// torrentLists are the torrent's videos, in the order of their names (an
// episode after another), and its subtitles.
func torrentLists(tp *engine.TorrentPlay) (videos, subs []PlayFile) {
	videos, subs = []PlayFile{}, []PlayFile{}
	files := tp.Files()
	root := commonFolder(files)
	for i, f := range files {
		if f.Pad {
			continue
		}
		pf := PlayFile{Index: i, Name: strings.TrimPrefix(f.Path, root), Current: i == tp.Index()}
		switch {
		case mpv.Subtitle(f.Path):
			subs = append(subs, pf)
		case play.Video(f.Path):
			videos = append(videos, pf)
		}
	}
	order := func(a, b PlayFile) int { return naturalCompare(a.Name, b.Name) }
	slices.SortStableFunc(videos, order)
	slices.SortStableFunc(subs, order)
	return videos, subs
}

// commonFolder is the folder every file is in ("Show/"), "" for none.
func commonFolder(files []engine.TorrentFile) string {
	if len(files) == 0 {
		return ""
	}
	first, _, ok := strings.Cut(files[0].Path, "/")
	if !ok {
		return ""
	}
	for _, f := range files {
		if !f.Pad && !strings.HasPrefix(f.Path, first+"/") {
			return ""
		}
	}
	return first + "/"
}

// naturalCompare orders names as people do: "Episode 2" before "Episode
// 10".
func naturalCompare(a, b string) int {
	a, b = strings.ToLower(a), strings.ToLower(b)
	digits := func(s string) int {
		n := 0
		for n < len(s) && s[n] >= '0' && s[n] <= '9' {
			n++
		}
		return n
	}
	for a != "" && b != "" {
		if i, j := digits(a), digits(b); i > 0 && j > 0 {
			x, y := strings.TrimLeft(a[:i], "0"), strings.TrimLeft(b[:j], "0")
			if len(x) != len(y) {
				return len(x) - len(y)
			}
			if c := strings.Compare(x, y); c != 0 {
				return c
			}
			a, b = a[i:], b[j:]
			continue
		}
		if a[0] != b[0] {
			return int(a[0]) - int(b[0])
		}
		a, b = a[1:], b[1:]
	}
	return len(a) - len(b)
}

// PlayOther has the window play another file of its torrent; the page
// then asks PlayInfo again.
func (s *Service) PlayOther(token string, index int) error {
	p := s.played(token)
	if p == nil || p.local == nil {
		return errors.New("this video is no longer open")
	}
	// The place in the one left.
	if pl := s.playerOf(token); pl != nil {
		pl.mu.Lock()
		st := pl.st
		pl.st.Loaded = false
		pl.mu.Unlock()
		if st.Loaded {
			s.PlayProgress(token, st.Time, st.Duration)
		}
	}
	tp, err := s.mgr.PlayTorrent(p.local.ID(), index)
	if err != nil {
		return err
	}
	s.poke()
	s.amu.Lock()
	s.plays[token] = &playing{local: tp}
	s.amu.Unlock()
	return nil
}

// PlayProgress saves the place in the window's video, to go on from there
// the next time.
func (s *Service) PlayProgress(token string, seconds, duration float64) {
	if p := s.played(token); p != nil {
		s.places().set(placeKey(p), seconds, duration)
	}
}

func (s *Service) places() *places {
	s.amu.Lock()
	defer s.amu.Unlock()
	if s.placed == nil {
		s.placed = openPlaces(filepath.Join(s.mgr.ConfigDir(), "player.json"))
	}
	return s.placed
}
