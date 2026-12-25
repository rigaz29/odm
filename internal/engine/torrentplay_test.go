package engine

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestPlayTorrent(t *testing.T) {
	f := newFakeTorrents(t, albumMeta())
	m := torrentManager(t, Settings{Torrent: TorrentSettings{Seed: SeedNever}})
	info := m.Create(AddOptions{URL: dotTorrent(t), Torrent: &TorrentJob{}, Start: true})
	f.waitAdd(t)
	d := m.get(info.ID)
	waitStatus(t, d, StatusDownloading)
	m.Pause(info.ID)
	waitStatus(t, d, StatusPaused)
	if err := m.SetTorrentFiles(info.ID, map[int]int{2: 0}); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []int{1, 9, -1} { // the pad, and no file
		if _, err := m.PlayTorrent(info.ID, bad); !errors.Is(err, errNoSuchFile) {
			t.Errorf("file %d: %v", bad, err)
		}
	}
	// A file left out is downloaded after all, and the paused download
	// starts.
	p, err := m.PlayTorrent(info.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if tj, _ := m.Torrent(info.ID); tj.Files[2].Skip {
		t.Error("the file watched is still left out")
	}
	waitStatus(t, d, StatusDownloading)
	if p.Name() != "02.flac" || p.Size() != 200 {
		t.Errorf("name %q, size %d", p.Name(), p.Size())
	}
	path, err := p.Path()
	if want := filepath.Join(d.Dir, d.FileName+".odmpart", "02.flac"); err != nil || path != want {
		t.Errorf("path %q, %v; want %q", path, err, want)
	}
	if n, err := p.Want(context.Background(), 50, 10, true); err != nil || n != 150 {
		t.Errorf("want at 50: %d, %v", n, err)
	}
	f.mu.Lock()
	streams := f.streams
	f.mu.Unlock()
	if len(streams) != 1 || streams[0] != [2]int64{2, 50} {
		t.Errorf("asked the backend %v", streams)
	}

	m.Pause(info.ID)
	waitStatus(t, d, StatusPaused)
	if _, err := p.Want(context.Background(), 0, 10, false); !errors.Is(err, errFilePaused) {
		t.Errorf("paused: %v", err)
	}
	m.Remove(info.ID)
	if _, err := p.Want(context.Background(), 0, 10, false); !errors.Is(err, errFileRemoved) {
		t.Errorf("removed: %v", err)
	}
	if _, err := m.PlayTorrent("nope", 0); err == nil {
		t.Error("a download that is not there plays")
	}
}
