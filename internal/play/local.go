package play

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Growing is a file on this computer still being written: a torrent's
// video while it downloads (engine.TorrentPlay).
type Growing interface {
	Name() string
	Size() int64
	// Path is where the file is now; it may move while it is read.
	Path() (string, error)
	// Want asks for n bytes from off first and returns how many bytes from
	// off can be read now. seek marks a request's first read.
	Want(ctx context.Context, off, n int64, seek bool) (int64, error)
}

const (
	// localChunk is the most read from the file at a time.
	localChunk = 1 << 20
	// localPoll is how often a read waiting for its bytes asks again.
	localPoll = 200 * time.Millisecond
	// openTries bounds the attempts at opening the file: it can be held a
	// moment while it is renamed into place.
	openTries = 25
)

// addLocal keeps a Growing source and returns its address.
func (p *Proxy) addLocal(src Source) (string, error) {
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
	p.sources[token] = &entry{src: src, used: p.now()}
	name := src.Local.Name()
	if name == "" {
		name = "video"
	}
	return p.base + "/f/" + token + "/" + url.PathEscape(name), nil
}

// localToken is the token of a request under /f/<token>/.
func localToken(r *http.Request) (string, bool) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/f/")
	if !ok {
		return "", false
	}
	token, _, _ := strings.Cut(rest, "/")
	return token, token != ""
}

// videoTypes are the types players expect, by extension: Windows' own
// table may lack them.
var videoTypes = map[string]string{
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm",
	".mkv": "video/x-matroska", ".avi": "video/x-msvideo", ".ts": "video/mp2t", ".m2ts": "video/mp2t",
	".wmv": "video/x-ms-wmv", ".flv": "video/x-flv", ".ogv": "video/ogg", ".mpg": "video/mpeg", ".mpeg": "video/mpeg",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".flac": "audio/flac", ".ogg": "audio/ogg", ".opus": "audio/ogg",
	".wav": "audio/wav",
}

// Video reports whether name is a video or audio file a player plays.
func Video(name string) bool { return videoTypes[strings.ToLower(filepath.Ext(name))] != "" }

// byteRange reads a Range header for a file of size bytes: the first and
// last byte asked for. ok is false for no range (or one ODM does not
// serve, such as several at once): the whole file is sent. bad is a range
// that starts past the end.
func byteRange(h string, size int64) (first, last int64, ok, bad bool) {
	spec, found := strings.CutPrefix(strings.TrimSpace(h), "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, size - 1, false, false
	}
	a, b, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return 0, size - 1, false, false
	}
	switch {
	case a == "":
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, size - 1, false, false
		}
		first = max(size-n, 0)
		last = size - 1
	default:
		var err error
		first, err = strconv.ParseInt(a, 10, 64)
		if err != nil || first < 0 {
			return 0, size - 1, false, false
		}
		last = size - 1
		if b != "" {
			l, err := strconv.ParseInt(b, 10, 64)
			if err != nil || l < first {
				return 0, size - 1, false, false
			}
			last = min(l, size-1)
		}
	}
	if first >= size {
		return 0, 0, false, true
	}
	return first, last, true, false
}

// serveLocal sends a Growing file, or the range of it the player asks for,
// waiting for each part until it is on the disk.
func serveLocal(w http.ResponseWriter, r *http.Request, g Growing) {
	size := g.Size()
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	if t := videoTypes[strings.ToLower(filepath.Ext(g.Name()))]; t != "" {
		h.Set("Content-Type", t)
	} else {
		h.Set("Content-Type", "application/octet-stream")
	}
	first, last, ranged, bad := byteRange(r.Header.Get("Range"), size)
	if bad {
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		http.Error(w, "the range starts past the end of the file", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	ctx := r.Context()
	length := last - first + 1
	if size == 0 {
		length = 0
	}
	// The first bytes before the answer, so that an error can still be
	// said (a paused download, an odm-libtorrent too old).
	avail := int64(0)
	if r.Method == http.MethodGet && length > 0 {
		var err error
		avail, err = waitFor(ctx, g, first, min(length, localChunk), true)
		if err != nil {
			if ctx.Err() == nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
			}
			return
		}
	}
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	if ranged {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if r.Method != http.MethodGet || length == 0 {
		return
	}
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, localChunk)
	off, end := first, last+1
	for off < end {
		if avail <= 0 {
			var err error
			if avail, err = waitFor(ctx, g, off, min(end-off, localChunk), false); err != nil {
				return // the answer is under way: the player sees it end
			}
		}
		n := min(avail, end-off, localChunk)
		read, err := readAt(ctx, g, buf[:n], off)
		if read > 0 {
			if _, werr := w.Write(buf[:read]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
		off += int64(read)
		avail -= int64(read)
	}
}

// waitFor asks for n bytes from off until some of them can be read.
func waitFor(ctx context.Context, g Growing, off, n int64, seek bool) (int64, error) {
	for {
		avail, err := g.Want(ctx, off, n, seek)
		if err != nil {
			return 0, err
		}
		if avail > 0 {
			return avail, nil
		}
		seek = false
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(localPoll):
		}
	}
}

// readAt reads len(buf) bytes at off from the file where it is now. The
// file is opened for each read and closed again, so that it can be
// renamed or moved into place meanwhile.
func readAt(ctx context.Context, g Growing, buf []byte, off int64) (int, error) {
	var last error
	for try := 0; try < openTries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(localPoll):
			}
		}
		path, err := g.Path()
		if err != nil {
			return 0, err
		}
		f, err := openShared(path)
		if err != nil {
			last = err
			continue
		}
		n, err := f.ReadAt(buf, off)
		f.Close()
		if errors.Is(err, io.EOF) && n == len(buf) {
			err = nil
		}
		return n, err
	}
	return 0, last
}

// openShared opens a file for reading that others may still write,
// rename or delete (local_windows.go).
var openShared = func(path string) (*os.File, error) { return os.Open(path) }
