package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
)

// A torrent's video watched while it downloads: the download runs as any
// other, and the player reads the file from the disk as its pieces come,
// asking for the ones it needs first (TorrentBackend.Stream).

// streamAhead is how far past what the player reads its pieces are asked
// for: some seconds of a film, so it plays on while the next ones come.
const streamAhead = 32 << 20

var (
	errFilePaused  = errors.New("the download is paused: start it to watch on")
	errFileRemoved = errors.New("the download was removed")
)

// TorrentPlay is a file of a torrent download being watched (internal/play
// serves it).
type TorrentPlay struct {
	m     *Manager
	id    string
	index int
	name  string
	size  int64

	mu      sync.Mutex
	readEnd int64 // where the last read stopped
}

// PlayTorrent gets the file of index of the torrent download id ready to
// be watched: a file left out is downloaded after all, and a download that
// is not running starts at once, past the number of downloads at once.
func (m *Manager) PlayTorrent(id string, index int) (*TorrentPlay, error) {
	d := m.get(id)
	if d == nil {
		return nil, fmt.Errorf("download not found")
	}
	d.mu.Lock()
	tj := d.Torrent
	var f TorrentFile
	err := error(nil)
	switch {
	case tj == nil:
		err = errNotTorrentJob
	case len(tj.Files) == 0:
		err = errFilesUnknown
	case index < 0 || index >= len(tj.Files) || tj.Files[index].Pad:
		err = errNoSuchFile
	default:
		f = tj.Files[index]
	}
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if Torrents == nil {
		return nil, errNoTorrents
	}
	if f.Skip {
		if err := m.SetTorrentFiles(id, map[int]int{index: PriorityNormal}); err != nil {
			return nil, err
		}
	}
	if d.status() != StatusComplete {
		m.StartNow(id)
	}
	name := f.Name
	if name == "" {
		name = f.Path
	}
	return &TorrentPlay{m: m, id: id, index: index, name: filepath.Base(filepath.FromSlash(name)), size: f.Size}, nil
}

// StartNow starts the download id at once, even past the number of
// downloads at once (Settings.Concurrent): it is being watched. A download
// running already, or complete, stays as it is.
func (m *Manager) StartNow(id string) {
	d := m.get(id)
	if d == nil {
		return
	}
	d.mu.Lock()
	if d.Status != StatusComplete && d.Status != StatusDownloading {
		d.Status = StatusQueued
		d.Err = ""
		d.pauseReq = false
	}
	queued := d.Status == StatusQueued
	d.mu.Unlock()
	m.mu.Lock()
	if queued && m.ctx != nil && !m.running[id] {
		m.running[id] = true
		m.active++
		go m.run(d)
	}
	m.mu.Unlock()
	m.changed(d)
}

// Name is the file's name.
func (p *TorrentPlay) Name() string { return p.name }

// Size is the file's size.
func (p *TorrentPlay) Size() int64 { return p.size }

// Path is where the file is now: under its part name while it downloads,
// under its own once the torrent finished.
func (p *TorrentPlay) Path() (string, error) {
	d := p.m.get(p.id)
	if d == nil {
		return "", errFileRemoved
	}
	save, names, _ := d.torrentLayout(false)
	name := names[p.index]
	if name == "" {
		return "", errNoSuchFile
	}
	return filepath.Join(save, filepath.FromSlash(name)), nil
}

// Want asks for n bytes of the file from off before the others and
// returns how many bytes from off are on the disk now (0 while the piece
// at off is not). seek is set on a player's first read of a request: one
// that does not go on where the last read stopped drops the pieces asked
// for before from the front.
func (p *TorrentPlay) Want(ctx context.Context, off, n int64, seek bool) (int64, error) {
	d := p.m.get(p.id)
	if d == nil {
		return 0, errFileRemoved
	}
	d.mu.Lock()
	status, skip := d.Status, d.Torrent != nil && p.index < len(d.Torrent.Files) && d.Torrent.Files[p.index].Skip
	d.mu.Unlock()
	switch {
	case status == StatusComplete && !skip:
		return max(p.size-off, 0), nil
	case status == StatusPaused || status == StatusError:
		return 0, errFilePaused
	case status != StatusDownloading:
		return 0, nil // queued, starting: the pieces come once it runs
	}
	b := Torrents
	if b == nil {
		return 0, errNoTorrents
	}
	p.mu.Lock()
	clear := seek && off != p.readEnd
	p.mu.Unlock()
	got, err := b.Stream(ctx, p.id, p.index, off, n, streamAhead, clear)
	if err != nil {
		if d.status() != StatusDownloading {
			return 0, nil // it stopped or finished meanwhile: ask again
		}
		return 0, err
	}
	if got > 0 {
		p.mu.Lock()
		p.readEnd = off + min(got, n)
		p.mu.Unlock()
	}
	return got, nil
}

// ID is the torrent download's, and Index the file's in it.
func (p *TorrentPlay) ID() string { return p.id }
func (p *TorrentPlay) Index() int { return p.index }

// Files are the torrent's files, by index, for the player's list of
// episodes and subtitles.
func (p *TorrentPlay) Files() []TorrentFile {
	d := p.m.get(p.id)
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Torrent == nil {
		return nil
	}
	return append([]TorrentFile(nil), d.Torrent.Files...)
}
