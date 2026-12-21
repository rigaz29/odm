package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// boundaryOverlap is how many bytes a later chunk re-reads from the chunk
// before it. The two copies are compared, so a connection that returns
// different bytes for the same offset is caught. 64 is long enough to be a
// real sample and far smaller than the minimum chunk.
const boundaryOverlap = 64

// errConflict means two reads of the same bytes did not match.
var errConflict = errors.New("connections returned different bytes")

// errConflictGaveUp is errConflict after the partial file was discarded
// and fetched again from the first byte.
var errConflictGaveUp = errors.New("downloaded data did not match; restarted from the first byte and it still did not match")

// conflictError is errConflict plus the file offset of the first byte that
// differed. Bytes before that offset are kept.
type conflictError struct {
	at int64
}

func (e *conflictError) Error() string { return errConflict.Error() }

func (e *conflictError) Unwrap() error { return errConflict }

// witness is a copy of bytes one connection read for a region another
// connection owns. It is compared when those bytes are written.
type witness struct {
	off  int64
	data []byte
}

// Download is a single managed download job.
type Download struct {
	mu sync.Mutex

	ID           string
	URL          string
	FinalURL     string
	FileName     string
	Dir          string
	BaseDir      string
	Categories   bool
	CategoryName string
	Headers      map[string]string
	Connections  int
	SpeedLimit   int64
	OpenWhenDone bool
	Queue        string
	Description  string
	Order        int
	// Checksum is the hash the finished file must have, "algo:hex" as
	// ParseChecksum gives it, or "".
	Checksum string
	// Convert is ConvertHEVC to convert the finished video to H.265 in
	// MP4 (convert.go), "" to keep it as it comes. After a conversion
	// ConvertedFrom and ConvertedTo are its sizes before and after, and
	// ConvertEncoder the
	// encoder; when it was kept as it came, ConvertNote says why (Note…)
	// and ConvertError gives ffmpeg's words, if any.
	Convert        string
	ConvertNote    string
	ConvertError   string
	ConvertedFrom  int64
	ConvertedTo    int64
	ConvertEncoder string

	Total   int64
	RangeOK bool
	Status  Status
	Err     string
	Chunks  []*Chunk
	// Stream is set for a segmented (HLS/DASH) download; see stream.go.
	Stream *StreamJob
	// Site is set for a video page that yt-dlp downloads; see site.go.
	Site *SiteJob
	// Torrent is set for a torrent; see torrent.go.
	Torrent *TorrentJob

	CreatedAt time.Time
	UpdatedAt time.Time

	client *http.Client
	// long is client with the longer wait for response headers a file's own
	// requests have (fileHeaderTimeout); nil until needed.
	long *http.Client
	// h1 serves several ranges at once over HTTP/1.1. The shared client may
	// use HTTP/2, which would put every range on one socket.
	h1      *http.Client
	limiter *Limiter
	shared  *Limiter
	cancel  context.CancelCauseFunc
	// transferCancel stops the connections of the current pass. It is separate
	// from cancel so one answered range can end the pass without pausing.
	transferCancel context.CancelFunc
	// abortCtx/abort belong to the current run; removed is set for good
	// once the download is being removed (see abandon).
	abortCtx context.Context
	abort    context.CancelFunc
	removed  bool
	// pauseReq records a Pause that arrived while no transfer context exists
	// yet (the manager has dispatched the download but Start has not run), so
	// Start honours it instead of the pause being silently dropped.
	pauseReq bool
	// retryBase is the first pause between attempts. Tests set a short
	// value. Zero keeps the 300ms default.
	retryBase time.Duration
	// beforeWrite runs after a filled buffer is in hand and before it is
	// written. Tests move the chunk end in that window. Nil otherwise.
	beforeWrite func()
	file        *os.File
	cookies     []*http.Cookie
	auth        func(host string) (string, string, bool)
	authz       *authorizer
	catDirs     map[string]string
	onUpdate    func(*Download, bool)
	// twin names another download of the torrent with info hashes v1 and
	// v2 that odm-libtorrent holds (Manager.torrentTwin); nil in tests
	// without a manager. inSession: this one's torrent is there, running,
	// paused or seeding, since this ODM added it.
	twin      func(id, v1, v2 string) string
	inSession bool

	// unsynced is set when bytes go to file after its last flush to the
	// disk, which was at syncedAt (persist). syncedAt is zeroed when
	// progress goes back, so the next update saves the state that no
	// longer counts those bytes. saveMu holds one save at a time.
	unsynced bool
	syncedAt time.Time
	saveMu   sync.Mutex

	// connLimit is how many connections this run may open, and connOpened
	// how many workers have been started. The next worker starts once any
	// connection stores file bytes after the last one opened (noteBytes): a
	// slow or stalled connection does not hold the others back, and a
	// server that refuses or never answers is not asked on more.
	connLimit  int
	connOpened int
	connWg     *sync.WaitGroup

	// alone is set once a ranged request is answered with the whole file.
	// Later passes and a resumed download use one connection.
	alone bool
	// sawIgnored is set for the pass that noticed that answer, so Start
	// fetches the remainder after the other connections have stopped.
	sawIgnored bool
	// pass changes when that answer is noticed. A read still holding the
	// previous plan does not write those bytes into the replacement chunk.
	pass int

	lastDone int64
	lastAt   time.Time
	speed    int64
	notifyAt time.Time

	// stallTimeout overrides DefaultStallTimeout when set. Tests use a
	// short value; a zero value means the default.
	stallTimeout time.Duration
	// headerTimeout overrides fileHeaderTimeout for a transfer's response
	// headers when set; tests use a short one.
	headerTimeout time.Duration

	// ETag and LastModified identify the representation on the server.
	// A resume sends one of them as If-Range and starts over when it no
	// longer matches.
	ETag         string
	LastModified string

	discardPart bool
	changed     bool
	verifying   bool // the finished file is being hashed
	// convState is convertWaiting or convertRunning while the finished
	// file converts, convProgress how far (0 to 1), and convCancel stops
	// it (Pause).
	convState    string
	convProgress float64
	convCancel   func()
	// replace makes finish overwrite the file at the final name: set while a
	// synchronization queue fetches a changed file again.
	replace bool

	// single is set once two connections disagreed. Later passes, and a
	// resume, stay on one connection.
	single bool
	// restarted is set when that single connection disagreed too and the
	// partial file was discarded. A download does this only once, kept
	// across pauses and restarts: a server that always disagrees then fails
	// instead of being downloaded again and again from the first byte.
	restarted bool

	conflicted bool
	conflictAt int64
	witnesses  []witness

	// runDone is closed when the current Start returns (nil before any).
	runDone chan struct{}

	// Segmented downloads: bytes on disk, and segments present / total.
	// A torrent's bytes downloaded are streamDone too.
	streamDone             int64
	streamHave, streamSegs int
	// A torrent's peers and seeds connected, and its upload speed.
	peers, seeds int
	uploadSpeed  int64
	// A finished torrent's seeding run: seedCancel ends it, seedDone is
	// closed once it has, seedStop says StopSeeding ended it.
	seedCancel context.CancelFunc
	seedDone   chan struct{}
	seedStop   bool
	// guarded is client wrapped by guardLocal for stream requests. It is
	// rebuilt when the client or the manifest (Readdress) changes, since
	// its verdict on the manifest is cached.
	guarded, guardedFrom *http.Client
	guardedFor           string
}

// New creates a queued download. Probing happens on the first Start.
func New(id, rawURL, dir string, conns int, headers map[string]string, speedLimit int64, client *http.Client) *Download {
	if conns <= 0 {
		conns = DefaultConnections
	}
	return &Download{
		ID:          id,
		URL:         rawURL,
		Dir:         dir,
		BaseDir:     dir,
		Connections: conns,
		Headers:     headers,
		SpeedLimit:  speedLimit,
		Status:      StatusQueued,
		client:      client,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
}

// SetLimiter attaches a shared rate limiter (a nil limiter disables limiting).
func (d *Download) SetLimiter(l *Limiter) {
	d.mu.Lock()
	d.shared = l
	if d.limiter == nil {
		d.limiter = l
	}
	d.mu.Unlock()
}

// SetSpeedLimit sets a per-download cap in bytes/sec (0 restores the shared one).
func (d *Download) SetSpeedLimit(bytesPerSecond int64) {
	d.mu.Lock()
	if bytesPerSecond > 0 {
		d.limiter = NewLimiter(bytesPerSecond)
	} else {
		d.limiter = d.shared
	}
	d.SpeedLimit = bytesPerSecond
	d.mu.Unlock()
}

// targetDirLocked is the folder a file of category cat goes to: the
// download's folder, or below it the category's when categories are on.
// The caller holds d.mu.
func (d *Download) targetDirLocked(cat string) string {
	dir := d.BaseDir
	if dir == "" {
		dir = d.Dir
	}
	if d.Categories {
		if custom := d.catDirs[cat]; strings.TrimSpace(custom) != "" {
			dir = custom
		} else {
			dir = filepath.Join(dir, cat)
		}
	}
	return dir
}

// SetOpenWhenDone toggles opening the file once the transfer completes.
func (d *Download) SetOpenWhenDone(v bool) {
	d.mu.Lock()
	d.OpenWhenDone = v
	d.mu.Unlock()
}

// SetAuthLookup installs the per-host site login lookup. A login is sent
// only to a host that asks for one (401), with the scheme it names.
func (d *Download) SetAuthLookup(fn func(host string) (string, string, bool)) {
	d.mu.Lock()
	d.auth = fn
	d.authz = newAuthorizer(fn)
	d.mu.Unlock()
}

// authorizer answers this download's authentication challenges; nil (no
// site logins) sends requests as they are.
func (d *Download) authorizer() *authorizer {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.authz
}

// SetCategoryDirs installs per-category destination folders.
func (d *Download) SetCategoryDirs(dirs map[string]string) {
	cp := make(map[string]string, len(dirs))
	for k, v := range dirs {
		cp[k] = v
	}
	d.mu.Lock()
	d.catDirs = cp
	d.mu.Unlock()
}

// SetOnUpdate registers a callback invoked when visible state changes.
// Its progress argument is true when only the bytes done changed.
func (d *Download) SetOnUpdate(fn func(d *Download, progress bool)) { d.onUpdate = fn }

// httpClient is the client for the next request of this download.
func (d *Download) httpClient() *http.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.client
}

// setClient makes later requests use c, after the proxy settings changed.
// A request already in flight finishes on the client it started with. The
// HTTP/1.1 copy for ranged connections was made from the old client, so it
// is dropped and made again from c on the next request.
func (d *Download) setClient(c *http.Client) {
	d.mu.Lock()
	d.client = c
	d.long, d.h1 = nil, nil
	d.mu.Unlock()
}

// closeIdle closes the idle sockets of the download's own transports after
// a pass: nothing would reuse them before they time out.
func (d *Download) closeIdle() {
	d.mu.Lock()
	long, h1 := d.long, d.h1
	d.mu.Unlock()
	for _, c := range []*http.Client{long, h1} {
		if c != nil {
			c.CloseIdleConnections()
		}
	}
}

// fileHeaderTimeout bounds the wait for response headers on a file's own
// requests: its probe and its transfers. It is much longer than the shared
// client's headerTimeout (playlists, keys, pages): a server that builds the
// file before answering (an archive or an export made on demand) sends
// nothing until it is done. A variable so tests can shorten it.
var fileHeaderTimeout = 5 * time.Minute

// fileClient is the client for a file's own requests: the shared one, with
// fileHeaderTimeout for the response headers.
func (d *Download) fileClient() *http.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.fileClientLocked()
}

func (d *Download) fileClientLocked() *http.Client {
	if d.client == nil {
		return nil
	}
	if d.long != nil {
		return d.long
	}
	tr, ok := d.client.Transport.(*http.Transport)
	if !ok {
		return d.client // a test's own transport
	}
	t := tr.Clone()
	t.ResponseHeaderTimeout = fileHeaderTimeout
	c := *d.client
	c.Transport = t
	d.long = &c
	return d.long
}

// headerWait bounds the wait for a transfer's response headers.
func (d *Download) headerWait() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.headerTimeout > 0 {
		return d.headerTimeout
	}
	return fileHeaderTimeout
}

// Start runs the transfer to completion, pause or error. It blocks.
func (d *Download) Start(parent context.Context) {
	ctx, cancel := context.WithCancelCause(parent)
	// abortCtx outlives a Stop: a recording assembles under it after its
	// own ctx is done, and only removing the download cancels it.
	abortCtx, abort := context.WithCancel(context.Background())
	defer abort()
	done := make(chan struct{})
	d.mu.Lock()
	d.runDone = done
	d.abortCtx, d.abort = abortCtx, abort
	if d.removed {
		abort()
	}
	d.mu.Unlock()
	defer close(done)
	defer func() {
		cancel(nil)
		d.mu.Lock()
		// Drop the spent cancel func: a Pause between this run and the next
		// must set pauseReq, not cancel a context that is already gone.
		d.cancel = nil
		d.pauseReq = false
		// A paused or failed run keeps no handle on the .odmpart: the next
		// run opens it again, and Windows refuses to rename or delete a
		// file that is still open.
		f := d.file
		d.file = nil
		d.mu.Unlock()
		if f != nil {
			_ = f.Close()
		}
	}()
	d.mu.Lock()
	if d.pauseReq {
		d.Status = StatusPaused
		d.mu.Unlock()
		d.notify(true)
		return
	}
	d.cancel = cancel
	d.Status = StatusDownloading
	d.Err = ""
	d.lastDone = 0
	d.lastAt = time.Now()
	// single and restarted stay set: a resume does not go back to parallel
	// connections, nor discard the partial file a second time.
	d.conflicted = false
	d.witnesses = nil
	d.mu.Unlock()
	d.notify(true)

	if d.Stream != nil {
		d.runStream(ctx)
		d.notify(true)
		return
	}
	if d.Site != nil {
		d.runSite(ctx)
		d.notify(true)
		return
	}
	if d.Torrent != nil {
		d.runTorrent(ctx)
		d.notify(true)
		return
	}

	// A representation change is fetched once more from the first byte.
	// A byte mismatch keeps the matching prefix on one connection, then,
	// if that also mismatches, fetches once more from the first byte.
	changes := 0
	prepareNext := true
	for pass := 0; pass < 5; pass++ {
		if prepareNext {
			if err := d.prepare(ctx); err != nil {
				// A cancelled context means pause (or shutdown) during the probe, not
				// a failure; same rule as the ctx.Err() check after the workers.
				if ctx.Err() != nil {
					d.mu.Lock()
					d.Status = StatusPaused
					d.mu.Unlock()
				} else {
					d.fail(err)
				}
				d.notify(true)
				return
			}
			prepareNext = false
		}

		transferCtx, transferCancel := context.WithCancel(ctx)
		d.mu.Lock()
		d.transferCancel = transferCancel
		d.witnesses = nil
		d.conflicted = false
		d.sawIgnored = false
		limit := d.Connections
		if !d.RangeOK || d.single || d.alone || limit < 1 {
			limit = 1
		}
		var wg sync.WaitGroup
		d.connLimit = limit
		d.connOpened = 1
		d.connWg = &wg
		d.mu.Unlock()
		wg.Add(1)
		go func() { defer wg.Done(); d.worker(transferCtx) }()
		wg.Wait()
		transferCancel()
		d.closeIdle()
		d.mu.Lock()
		d.connWg = nil
		d.transferCancel = nil
		paused := ctx.Err() != nil
		complete := d.allCompleteLocked()
		status := d.Status
		changed := d.changed
		d.changed = false
		conflicted := d.conflicted
		at := d.conflictAt
		single := d.single
		restarted := d.restarted
		again := d.sawIgnored
		d.conflicted = false
		d.mu.Unlock()

		if paused {
			// A disagreement noticed as the user pauses still sticks: the
			// resume keeps the matching prefix and uses one connection.
			if again && !changed {
				d.planAlone()
			} else if conflicted && !single && !changed {
				d.adoptSingle(at)
			}
			d.mu.Lock()
			d.Status = StatusPaused
			d.mu.Unlock()
			d.notify(true)
			return
		}
		if changed {
			if changes >= 1 {
				d.fail(errRepresentationChanged)
				d.notify(true)
				return
			}
			changes++
			prepareNext = true
			d.mu.Lock()
			// The bytes on disk belong to the old file. A later pass may
			// use every connection again.
			d.single = false
			d.restarted = false
			d.alone = false
			d.Status = StatusDownloading
			d.Err = ""
			d.mu.Unlock()
			continue
		}
		if again && status != StatusError {
			d.planAlone()
			d.mu.Lock()
			complete = d.allCompleteLocked()
			d.mu.Unlock()
			if complete {
				if err := d.finish(); err != nil {
					d.fail(err)
				} else {
					d.mu.Lock()
					d.Status = StatusComplete
					d.mu.Unlock()
				}
				d.notify(true)
				return
			}
			continue
		}
		if conflicted {
			if single && restarted {
				d.fail(errConflictGaveUp)
				d.notify(true)
				return
			}
			if single {
				if err := d.restartFromZero(); err != nil {
					d.fail(err)
					d.notify(true)
					return
				}
				continue
			}
			d.adoptSingle(at)
			continue
		}

		switch {
		case complete:
			if err := d.finish(); err != nil {
				d.fail(err)
			} else {
				d.mu.Lock()
				d.Status = StatusComplete
				d.mu.Unlock()
			}
		case status != StatusError:
			d.fail(errors.New("transfer ended with unfinished chunks"))
		}
		d.notify(true)
		return
	}
	d.fail(errConflictGaveUp)
	d.notify(true)
}

func (d *Download) prepare(ctx context.Context) error {
	d.mu.Lock()
	needProbe := len(d.Chunks) == 0
	rawURL, headers := d.URL, d.Headers
	d.mu.Unlock()

	if needProbe {
		p, err := d.inspect(ctx, rawURL, headers)
		if err != nil {
			return err
		}
		d.applyProbe(p)
	} else if err := d.revalidate(ctx); err != nil {
		return err
	}
	return d.openTarget(needProbe)
}

// applyProbe stores a first probe and builds the chunk plan. The caller
// does not hold d.mu.
func (d *Download) applyProbe(p *Probe) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.FinalURL = p.FinalURL
	if d.FileName == "" {
		d.FileName = p.FileName
	}
	d.Total = p.Total
	d.RangeOK = p.RangeOK
	d.ETag = p.ETag
	d.LastModified = p.LastModified
	d.cookies = p.Cookies
	if d.Connections <= 0 {
		d.Connections = DefaultConnections
	}
	if d.SpeedLimit != 0 && d.limiter == nil {
		d.limiter = NewLimiter(d.SpeedLimit)
	}
	d.planLocked(p)
}

// revalidate runs before a resume. When the saved ETag, Last-Modified or
// size no longer matches, the partial file is discarded and planned again.
func (d *Download) revalidate(ctx context.Context) error {
	d.mu.Lock()
	rawURL, headers := d.URL, d.Headers
	etag, modified, total, ranged := d.ETag, d.LastModified, d.Total, d.RangeOK
	done := d.doneLocked()
	d.mu.Unlock()

	p, err := d.inspect(ctx, rawURL, headers)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cookies = p.Cookies
	if p.FinalURL != "" {
		d.FinalURL = p.FinalURL
	}
	if !representationDiffers(etag, modified, total, ranged, done, p) {
		if p.ETag != "" {
			d.ETag = p.ETag
		}
		if p.LastModified != "" {
			d.LastModified = p.LastModified
		}
		return nil
	}
	d.ETag = p.ETag
	d.LastModified = p.LastModified
	d.Total = p.Total
	d.RangeOK = p.RangeOK
	d.planLocked(p)
	d.discardPart = true
	return nil
}

// planLocked replaces the chunk list from a probe. The caller holds d.mu.
func (d *Download) planLocked(p *Probe) {
	conns := d.Connections
	if conns < 1 {
		conns = 1
	}
	d.syncedAt = time.Time{} // progress went back: save it at the next update
	if p.RangeOK && p.Total > 0 {
		d.Chunks = NewPlan(p.Total, conns)
		return
	}
	// One stream; with the size unknown the chunk is open-ended and gets its
	// end when the response does.
	end := p.Total - 1
	if p.Total <= 0 {
		end = -1
	}
	d.Chunks = []*Chunk{{ID: 0, Start: 0, End: end}}
}

// representationDiffers reports whether p is a different file from the one
// already partly stored. A missing saved validator does not count, so state
// written before validators were kept still resumes. A different size, or a
// ranged download whose server no longer accepts ranges, does.
func representationDiffers(etag, modified string, total int64, ranged bool, done int64, p *Probe) bool {
	if total > 0 && p.Total > 0 && total != p.Total {
		return true
	}
	if etag != "" && p.ETag != "" && etag != p.ETag {
		return true
	}
	if modified != "" && p.LastModified != "" && modified != p.LastModified {
		return true
	}
	if ranged && !p.RangeOK && done > 0 {
		return true
	}
	return false
}

// openTarget opens the .odmpart file. A fresh download (first probe) claims
// a name nobody uses yet, because finishing used to delete whatever file
// already had the name, and two downloads with one name shared an .odmpart.
// A resumed download keeps the name it claimed, and the folder its stored
// bytes are in.
func (d *Download) openTarget(fresh bool) error {
	d.mu.Lock()
	if d.FileName == "" {
		d.FileName = "download.bin"
	}
	discard := d.discardPart
	d.discardPart = false
	existing := d.file
	dir := d.targetDirLocked(d.category())
	started, name := d.Dir, d.FileName
	// A stream assembles its file at the end; pre-sizing it would only
	// double the disk space used while the segments are on disk too.
	rangeOK, total := d.RangeOK && d.Stream == nil, d.Total
	// A file's progress is its chunks, which count the bytes in its
	// .odmpart; a stream, a page or a torrent keeps its own elsewhere.
	plain := d.Stream == nil && d.Site == nil && d.Torrent == nil
	stored := d.storedEndLocked()
	d.mu.Unlock()

	if existing != nil && !fresh {
		if discard {
			if err := existing.Truncate(0); err != nil {
				return err
			}
		}
		if rangeOK && total > 0 {
			return existing.Truncate(total)
		}
		return nil
	}

	if !fresh && started != "" && started != dir && startedIn(started, name) {
		// The download keeps the folder it started in, where its bytes are.
		// A category folder that changed since (renamed, given another
		// place, or applied after a restart) is for downloads that have not
		// started; resuming there left the bytes behind and opened an empty
		// file in their place.
		dir = started
	}
	d.mu.Lock()
	d.Dir = dir
	d.mu.Unlock()
	final := filepath.Join(dir, name)
	tmp := final + ".odmpart"

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var f *os.File
	var err error
	if !fresh && plain && stored > 0 {
		f, err = os.OpenFile(tmp, os.O_RDWR, 0)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// The .odmpart is gone, and the bytes it held with it: deleted,
			// or taken with the finished file by an antivirus program after
			// finishing failed. Created again empty, every stored byte was a
			// zero and the download complete at once.
			d.forgetProgress()
		case err != nil:
			return err
		default:
			if st, serr := f.Stat(); serr == nil && st.Size() < stored {
				// Shorter than the bytes counted in it: it is not the file
				// they were stored in.
				d.forgetProgress()
				discard = true
			}
		}
	}
	switch {
	case fresh:
		var claimed string
		claimed, f, err = claimName(dir, filepath.Base(final))
		if err != nil {
			return err
		}
		d.mu.Lock()
		d.FileName = claimed
		d.mu.Unlock()
	case f == nil:
		f, err = os.OpenFile(tmp, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return err
		}
	}
	if discard {
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return err
		}
	}
	if rangeOK && total > 0 {
		if err := f.Truncate(total); err != nil {
			_ = f.Close()
			return err
		}
	}
	d.mu.Lock()
	d.file = f
	d.mu.Unlock()
	return nil
}

// startedIn reports whether a download named name keeps its bytes in dir:
// its .odmpart there, or the folder a stream keeps its pieces in.
func startedIn(dir, name string) bool {
	for _, p := range []string{name + ".odmpart", name + ".odmparts"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err == nil {
			return true
		}
	}
	return false
}

// storedEndLocked is one past the last byte the chunks count as written.
// The caller holds d.mu.
func (d *Download) storedEndLocked() int64 {
	var end int64
	for _, c := range d.Chunks {
		if c.Done > 0 && c.Start+c.Done > end {
			end = c.Start + c.Done
		}
	}
	return end
}

// forgetProgress plans the download again from its first byte, for a
// partial file whose bytes are gone. Unlike restartFromZero it is not the
// one restart a server that disagrees with itself is given.
func (d *Download) forgetProgress() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.witnesses = nil
	d.syncedAt = time.Time{} // progress went back: save it at the next update
	conns := max(d.Connections, 1)
	switch {
	case d.RangeOK && d.Total > 0:
		d.Chunks = NewPlan(d.Total, conns)
	case d.Total > 0:
		d.Chunks = []*Chunk{{ID: 0, Start: 0, End: d.Total - 1}}
	default:
		d.Chunks = []*Chunk{{ID: 0, Start: 0, End: -1}}
	}
}

// idleRecheck is how often a connection with nothing to do looks again for
// a slow connection to take over, while others still work.
const idleRecheck = 250 * time.Millisecond

func (d *Download) worker(ctx context.Context) {
	// lastPace is this connection's speed on its last chunk: bytes over
	// the time it took, measured here because a chunk done in less than
	// paceWindow has no pace of its own.
	var lastPace int64
	for {
		if ctx.Err() != nil {
			return
		}
		ch := d.takeChunk()
		if ch == nil {
			ch = d.trySplit(lastPace)
		}
		if ch == nil {
			// Nothing to take now. A fast connection stays while others
			// work: a slow one's pace is known only after a while, and
			// then its rest can be taken over. It holds no request
			// meanwhile.
			if lastPace <= 0 || !d.othersWorking() {
				return
			}
			if sleepCtx(ctx, idleRecheck) != nil {
				return
			}
			continue
		}
		d.mu.Lock()
		before := ch.Done
		d.mu.Unlock()
		began := time.Now()
		err := d.fetchWithRetry(ctx, ch)
		d.mu.Lock()
		if n, secs := ch.Done-before, time.Since(began).Seconds(); n > 0 && secs > 0 {
			lastPace = int64(float64(n) / secs)
		}
		d.mu.Unlock()
		if errors.Is(err, errRepresentationChanged) {
			d.noteChanged()
			d.mu.Lock()
			ch.claimed = false
			d.mu.Unlock()
			return
		}
		if errors.Is(err, errIgnoredRange) {
			d.mu.Lock()
			ch.claimed = false
			d.mu.Unlock()
			d.noteIgnoredRange()
			return
		}
		d.mu.Lock()
		ch.claimed = false
		d.mu.Unlock()
		if err == nil {
			continue
		}
		var conflict *conflictError
		if errors.As(err, &conflict) {
			d.noteConflict(conflict.at)
			return
		}
		// Pause cancels the parent context. A disagreement cancels only this
		// pass. Neither one is a failed download.
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return
		}
		d.mu.Lock()
		d.Err = err.Error()
		d.Status = StatusError
		d.mu.Unlock()
		return
	}
}

// othersWorking reports whether some chunk is still being fetched.
func (d *Download) othersWorking() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.Chunks {
		if c.claimed && !c.Complete() {
			return true
		}
	}
	return false
}

func (d *Download) takeChunk() *Chunk {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.Chunks {
		if !c.Complete() && !c.claimed {
			c.claimed = true
			return c
		}
	}
	return nil
}

func (d *Download) trySplit(helperPace int64) *Chunk {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.alone {
		return nil
	}
	nc, ok := splitFor(d.Chunks, MinChunkSize, helperPace)
	if !ok {
		return nil
	}
	nc.claimed = true
	d.Chunks = append(d.Chunks, nc)
	return nc
}

func (d *Download) fetchWithRetry(ctx context.Context, ch *Chunk) error {
	var err error
	backoff := d.retryDelay()
	for attempt := 0; attempt < MaxRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d.mu.Lock()
		before := ch.Done
		d.mu.Unlock()
		err = d.fetch(ctx, ch)
		if err == nil || errors.Is(err, errIgnoredRange) || errors.Is(err, errRepresentationChanged) || errors.Is(err, errConflict) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// An attempt that stored bytes before it failed (a stall, or a cut
		// after some data) was not a wasted one: the count and the pause
		// start over, so a connection that keeps making progress between
		// failures is not given up on after MaxRetries of them. Attempts
		// with no progress still run out.
		d.mu.Lock()
		progressed := ch.Done > before
		d.mu.Unlock()
		if progressed {
			attempt = -1 // the loop's attempt++ makes it 0
			backoff = d.retryDelay()
		}
		if serr := sleepCtx(ctx, retryWait(err, backoff)); serr != nil {
			return serr
		}
		if !progressed && backoff < 8*time.Second {
			backoff *= 2
		}
	}
	return err
}

func (d *Download) fetch(ctx context.Context, ch *Chunk) error {
	d.mu.Lock()
	if ch.retired {
		d.mu.Unlock()
		return errIgnoredRange
	}
	if ch.Complete() {
		d.mu.Unlock()
		return nil
	}
	if !d.RangeOK && ch.Done > 0 {
		// Without ranges the server sends the file from its first byte, so a
		// retry or a resume cannot carry on where the last attempt stopped.
		// Count from zero again; the same bytes go to the same offsets.
		ch.Done = 0
	}
	start, end := ch.Next(), ch.End
	ch.startPace(time.Now())
	rangeOK := d.RangeOK
	conns := d.Connections
	finalURL := d.FinalURL
	headers := headersFor(d.Headers, d.URL, d.FinalURL)
	cookies := d.cookies
	etag, modified := d.ETag, d.LastModified
	total := d.Total
	reqStart, overlap := d.overlapLocked(ch, start, end, rangeOK)
	alone := d.alone
	pass := d.pass
	d.mu.Unlock()
	client := d.segmentClient(rangeOK, conns)
	// If-Range takes a strong validator only (RFC 9110): a server like Go's
	// own answers a weak ETag with the whole file, and every range would
	// then come back as a 200. Last-Modified, or nothing, stands in.
	validator := etag
	if validator == "" || strings.HasPrefix(validator, "W/") {
		validator = modified
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, finalURL, nil)
	if err != nil {
		return err
	}
	applyHeaders(req, headers)
	if rangeOK {
		// The body is written at this offset, so it must be the file's own
		// bytes. Go's transport already leaves out gzip when a Range is set;
		// this is for servers that compress unasked, and it replaces an
		// Accept-Encoding set on the download, which would ask for the very
		// compressed bytes that cannot be written here.
		req.Header.Set("Accept-Encoding", "identity")
		if validator != "" {
			req.Header.Set("If-Range", validator)
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", reqStart, end))
	}
	// The probe's cookies come from the final address's own answer.
	addCookies(req, cookies)

	resp, err := d.authorizer().do(req, func(r *http.Request) (*http.Response, error) {
		return d.exchange(ctx, client, r)
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := busyResponse(resp, time.Now()); err != nil {
		return err
	}

	if rangeOK {
		switch resp.StatusCode {
		case http.StatusPartialContent:
			if cs, ce, ct, ok := ParseContentRange(resp.Header.Get("Content-Range")); ok {
				switch {
				case cs != reqStart:
					return fmt.Errorf("range mismatch: asked %d, got %d", reqStart, cs)
				case ce < cs:
					return fmt.Errorf("range mismatch: got %d-%d", cs, ce)
				case total > 0 && ct > 0 && ct != total:
					// The file on the server has another size: it is not
					// the file the other connections are fetching, even
					// when the server sends no validator to say so. A
					// range that ends past the one asked for is kept; only
					// the bytes of this chunk are read from it.
					return errRepresentationChanged
				}
			}
		case http.StatusOK:
			// A 200 is the whole file. A shorter length is not that file.
			if resp.ContentLength >= 0 && total > 0 && resp.ContentLength != total {
				return fmt.Errorf("server ignored Range (status %s)", resp.Status)
			}
			// A different validator means the file itself changed. A 200
			// for the whole file is kept only when the validator still matches.
			if validator != "" && wholeFileRange(start, end, total) && !wholeFileOK(start, end, total, etag, modified, resp) {
				return errRepresentationChanged
			}
			if validatorMismatch(etag, modified, resp) {
				return errRepresentationChanged
			}
			if !wholeFileRange(start, end, total) {
				switch {
				case !alone && start == 0:
					// This chunk asked from byte 0, so the body is already at
					// its offset: keep it and run on to the end of the file
					// on this connection, instead of dropping it and asking
					// again. If another connection went alone first, this
					// one stops like any other.
					p, ok := d.takeWholeFile(ch)
					if !ok {
						return errIgnoredRange
					}
					pass = p
				case !alone:
					return errIgnoredRange
				default:
					// This connection is already the only one. Skip the
					// prefix that is already stored and write the rest at
					// its offset.
					if err := discardPrefix(ctx, resp.Body, start, d.readStall()); err != nil {
						return err
					}
				}
			}
		default:
			return fmt.Errorf("server ignored Range (status %s)", resp.Status)
		}
	} else {
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			return fmt.Errorf("unexpected status: %s", resp.Status)
		}
		// Without ranges every answer is the whole file. One of another
		// length, or with another validator, is another file (a page in
		// its place, or a new version); written over the stored bytes it
		// would be cut at the old size or mixed with them.
		if total > 0 && resp.ContentLength >= 0 && resp.ContentLength != total {
			return errRepresentationChanged
		}
		if validatorMismatch(etag, modified, resp) {
			return errRepresentationChanged
		}
	}

	if overlap > 0 && resp.StatusCode == http.StatusPartialContent {
		sample := make([]byte, overlap)
		gotN := 0
		for gotN < overlap {
			n, rerr := readWithIdle(ctx, resp.Body, sample[gotN:], d.readStall())
			gotN += n
			if gotN >= overlap {
				break
			}
			if rerr != nil {
				return rerr
			}
		}
		// These bytes belong to the previous chunk. Compare them, or hold
		// them until that chunk writes the same offset. Do not store them
		// again from this connection.
		if err := d.checkOverlap(reqStart, sample); err != nil {
			return err
		}
	}

	buf := make([]byte, 64*1024)
	pos := start
	early := false
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, rerr := readWithIdle(ctx, resp.Body, buf, d.readStall())
		if n > 0 {
			if d.beforeWrite != nil {
				d.beforeWrite()
			}
			// The end can move while this buffer is in hand: another
			// connection may have taken the tail. Count and write only the
			// bytes that still belong to this chunk. A copy another
			// connection already read for this offset is compared before
			// and after the write.
			d.mu.Lock()
			if d.pass != pass {
				d.mu.Unlock()
				return errIgnoredRange
			}
			limit := ch.End
			writeN := ownedSpan(pos, n, limit)
			var mismatchAt int64
			bad := false
			if writeN > 0 {
				if at, mis := d.mismatchLocked(pos, buf[:writeN]); mis {
					mismatchAt, bad = at, true
				}
			}
			d.mu.Unlock()
			if bad {
				return &conflictError{at: mismatchAt}
			}
			if writeN > 0 {
				if _, werr := d.file.WriteAt(buf[:writeN], pos); werr != nil {
					return werr
				}
				d.mu.Lock()
				d.unsynced = true
				counted := ownedSpan(pos, writeN, ch.End)
				if counted > 0 {
					if at, mis := d.mismatchLocked(pos, buf[:counted]); mis {
						d.mu.Unlock()
						return &conflictError{at: at}
					}
					d.consumeWitnessLocked(pos, buf[:counted])
					ch.Done += int64(counted)
					ch.notePace(int64(counted), time.Now())
				}
				limit = ch.End
				d.mu.Unlock()
				pos += int64(counted)
				d.notify(false)
				if counted > 0 {
					d.noteBytes(ctx)
					if werr := d.limiter.Wait(ctx, counted); werr != nil {
						return werr
					}
				}
			}
			if limit >= 0 && pos > limit {
				break
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				early = true
				break
			}
			return rerr
		}
	}
	if !early {
		return nil
	}
	d.mu.Lock()
	if ch.End < 0 {
		// Size unknown: the response ending is the end of the file. A body
		// cut off by a dropped connection fails with an error before this.
		ch.End = ch.Start + ch.Done - 1
		d.Total = ch.Start + ch.Done
	}
	complete := ch.Complete()
	d.mu.Unlock()
	// A body that ended short after some bytes is not a failure: the
	// worker takes the chunk up again from its last byte, so a server that
	// caps each 206 (at 1 MiB, say) still finishes a large chunk. Only a
	// response that wrote nothing counts against MaxRetries, with the usual
	// backoff, rather than being asked again at once forever. Without
	// ranges the next attempt starts again at the first byte, so a short
	// answer is no progress either: asked again at once, it was asked for
	// ever, thousands of times a second.
	if !complete && (pos == start || !rangeOK) {
		return errShortBody
	}
	return nil
}

// segmentClient returns the HTTP/1.1 client when more than one ranged
// connection will run. One stream keeps the shared client.
func (d *Download) segmentClient(rangeOK bool, conns int) *http.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	long := d.fileClientLocked()
	if long == nil || !rangeOK || conns <= 1 {
		return long
	}
	if d.h1 != nil {
		return d.h1
	}
	var base *http.Transport
	if long.Transport != nil {
		tr, ok := long.Transport.(*http.Transport)
		if !ok {
			return long
		}
		base = tr
	}
	d.h1 = &http.Client{
		Transport:     segmentTransport(base),
		CheckRedirect: d.client.CheckRedirect,
		Jar:           d.client.Jar,
		Timeout:       d.client.Timeout,
	}
	return d.h1
}

// errShortBody means a response ended cleanly (io.EOF) without writing a
// byte of the chunk. A connection cut mid-body with a Content-Length gives
// io.ErrUnexpectedEOF instead, which is retried as any failure.
var errShortBody = errors.New("connection closed early")

func (d *Download) retryDelay() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.retryBase > 0 {
		return d.retryBase
	}
	return 300 * time.Millisecond
}

// ownedSpan is how many of the n bytes at pos still fall inside a chunk
// whose inclusive end is limit. A negative limit means the end is open.
func ownedSpan(pos int64, n int, limit int64) int {
	if n <= 0 {
		return 0
	}
	if limit < 0 || pos+int64(n) <= limit+1 {
		return n
	}
	remain := limit + 1 - pos
	if remain <= 0 {
		return 0
	}
	return int(remain)
}

// errStalled means a connection produced no bytes within the idle limit,
// while waiting for response headers or while reading the body. The chunk
// is retried from the last byte written. A pause is not a stall: the caller
// returns the context error before counting a retry.
var errStalled = errors.New("connection stalled")

// exchange sends req and returns when the response headers arrive. The
// header limit (headerWait) bounds that wait, then it is stopped so a long
// body is not cut short.
// Pausing cancels ctx and is reported as ctx.Err(). client is the connection
// that should send req, so a segmented download keeps its HTTP/1.1 transport.
func (d *Download) exchange(ctx context.Context, client *http.Client, req *http.Request) (*http.Response, error) {
	headerCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(d.headerWait(), cancel)
	resp, err := client.Do(req.WithContext(headerCtx))
	if timer.Stop() {
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
		return resp, nil
	}
	cancel()
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, errStalled
}

// cancelOnClose releases the header context once the body is finished.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func (d *Download) readStall() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stallTimeout > 0 {
		return d.stallTimeout
	}
	return DefaultStallTimeout
}

// readAllIdle reads body to its end, or to limit bytes, with the stall
// limit on each read, as a file connection has: a manifest or key whose
// server stops sending part way fails with errStalled instead of holding
// the download until it is paused.
func readAllIdle(ctx context.Context, body io.ReadCloser, limit int64, idle time.Duration) ([]byte, error) {
	var out []byte
	buf := make([]byte, 32*1024)
	for int64(len(out)) < limit {
		next := buf[:min(int64(len(buf)), limit-int64(len(out)))]
		n, err := readWithIdle(ctx, body, next, idle)
		out = append(out, next[:n]...)
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// readWithIdle returns the next read, or errStalled when idle elapses with
// no bytes. Closing the body unblocks a Read left behind in that case.
func readWithIdle(ctx context.Context, body io.ReadCloser, buf []byte, idle time.Duration) (int, error) {
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := body.Read(buf)
		done <- result{n, err}
	}()
	timer := time.NewTimer(idle)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		_ = body.Close()
		return 0, ctx.Err()
	case <-timer.C:
		_ = body.Close()
		return 0, errStalled
	case res := <-done:
		return res.n, res.err
	}
}

// noteBytes records that a connection stored file bytes: one more
// connection starts, up to the limit. Bytes from any connection count, so
// one that never answers does not hold the rest back. A worker that failed
// does not stop it either: the others may still complete the run.
func (d *Download) noteBytes(ctx context.Context) {
	d.mu.Lock()
	if d.connWg == nil || d.alone || d.connOpened >= d.connLimit {
		d.mu.Unlock()
		return
	}
	d.connOpened++
	wg := d.connWg
	d.mu.Unlock()
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.worker(ctx)
	}()
}

// errRepresentationChanged means the server no longer serves the bytes this
// download has partly stored. The partial file is discarded and fetched again.
var errRepresentationChanged = errors.New("file on the server changed")

// wholeFileOK reports whether a 200 response is the file this request already
// asked for in full. Some servers answer 200, not 206, when the range covers
// every byte and the validator still matches.
func wholeFileOK(start, end, total int64, etag, modified string, resp *http.Response) bool {
	if total <= 0 || start != 0 || end != total-1 {
		return false
	}
	switch {
	case etag != "":
		if resp.Header.Get("ETag") != etag {
			return false
		}
	case modified != "":
		if resp.Header.Get("Last-Modified") != modified {
			return false
		}
	default:
		return false
	}
	if n := resp.ContentLength; n >= 0 && n != total {
		return false
	}
	return true
}

func (d *Download) noteChanged() {
	d.mu.Lock()
	d.changed = true
	cancel := d.transferCancel
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// validatorMismatch reports whether the response names a different
// representation than the one this download stored. A missing response
// validator does not count.
func validatorMismatch(etag, modified string, resp *http.Response) bool {
	if etag != "" {
		got := resp.Header.Get("ETag")
		return got != "" && got != etag
	}
	if modified != "" {
		got := resp.Header.Get("Last-Modified")
		return got != "" && got != modified
	}
	return false
}

// errIgnoredRange means the server answered a smaller range with the whole
// file. The body is not written at the range offset. Finished bytes stay,
// and the download continues on one connection.
var errIgnoredRange = errors.New("server returned the whole file for a range")

// wholeFileRange reports whether [start, end] already covers the whole file.
// end < 0 is an open-ended range.
func wholeFileRange(start, end, total int64) bool {
	if start != 0 {
		return false
	}
	if total <= 0 {
		return end < 0
	}
	return end < 0 || end >= total-1
}

// discardPrefix reads n bytes and drops them. A 200 body starts at byte 0,
// so the single connection skips the prefix already stored. Each read has
// the stall limit, as the prefix can be most of a large file.
func discardPrefix(ctx context.Context, body io.ReadCloser, n int64, idle time.Duration) error {
	buf := make([]byte, 64*1024)
	var dropped int64
	for dropped < n {
		if err := ctx.Err(); err != nil {
			return err
		}
		want := n - dropped
		if want > int64(len(buf)) {
			want = int64(len(buf))
		}
		nr, err := readWithIdle(ctx, body, buf[:want], idle)
		dropped += int64(nr)
		if err != nil {
			if errors.Is(err, io.EOF) && dropped >= n {
				return nil
			}
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("whole-file response ended before byte %d", n)
			}
			return err
		}
	}
	return nil
}

// takeWholeFile makes ch, which starts at byte 0 and got the whole file as
// a 200, the only chunk: it now runs to the end of the file. The other
// chunks are retired and their connections stop at their next write (the
// pass changes) or their next request; bytes they stored are written again
// by this one, which is the same file (its validator matched). It reports
// false when another connection already put the download on one
// connection, and returns the new pass for the caller's own writes.
func (d *Download) takeWholeFile(ch *Chunk) (int, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.alone || ch.retired || d.Total <= 0 {
		return d.pass, false
	}
	d.alone = true
	d.pass++
	for _, c := range d.Chunks {
		if c != ch {
			c.retired = true
		}
	}
	ch.End = d.Total - 1
	d.Chunks = []*Chunk{ch}
	return d.pass, true
}

// noteIgnoredRange records that a range was answered with the whole file
// and stops the other connections of this pass. The plan is rebuilt after
// they have stopped.
func (d *Download) noteIgnoredRange() {
	d.mu.Lock()
	if d.alone {
		d.mu.Unlock()
		return
	}
	d.alone = true
	d.sawIgnored = true
	d.pass++
	cancel := d.transferCancel
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// overlapLocked decides whether this request should re-read the bytes just
// before start. The caller holds d.mu. A chunk's first request always does.
// A resumed request does only when those bytes are already stored, which is
// how a fallback re-checks the prefix it kept.
func (d *Download) overlapLocked(ch *Chunk, start, end int64, rangeOK bool) (reqStart int64, overlap int) {
	reqStart = start
	if !rangeOK || start <= 0 || end < start {
		return reqStart, 0
	}
	win := int64(boundaryOverlap)
	if win > start {
		win = start
	}
	if start != ch.Start && d.writtenPrefixLocked(start-win, start) != start {
		return reqStart, 0
	}
	return start - win, int(win)
}

// checkOverlap compares sample with bytes already stored at off. The part
// not stored yet is remembered and compared when the owning chunk writes it.
func (d *Download) checkOverlap(off int64, sample []byte) error {
	d.mu.Lock()
	end := off + int64(len(sample))
	have, f := d.writtenPrefixLocked(off, end), d.file
	d.mu.Unlock()
	if have > off && f != nil {
		// Read outside the lock, which the windows take too: stored bytes
		// do not change.
		n := int(have - off)
		got := make([]byte, n)
		rn, err := f.ReadAt(got, off)
		if rn != n || (err != nil && !errors.Is(err, io.EOF)) {
			if err != nil {
				return err
			}
			return &conflictError{at: off}
		}
		if !bytes.Equal(got, sample[:n]) {
			return &conflictError{at: differAt(off, got, sample[:n])}
		}
		if have >= end {
			return nil
		}
		sample = sample[n:]
		off = have
	}
	if len(sample) > 0 {
		d.mu.Lock()
		d.addWitnessLocked(off, sample)
		d.mu.Unlock()
	}
	return nil
}

// noteConflict records the earliest offset that disagreed and stops the
// other connections of this pass. The caller does not hold d.mu.
func (d *Download) noteConflict(at int64) {
	d.mu.Lock()
	if !d.conflicted || at < d.conflictAt {
		d.conflictAt = at
		d.conflicted = true
	}
	cancel := d.transferCancel
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// adoptSingle keeps bytes before at and continues the download on one connection.
func (d *Download) adoptSingle(at int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.single = true
	d.witnesses = nil
	d.rewindLocked(at)
	d.Status = StatusDownloading
	d.Err = ""
}

// restartFromZero drops the partial file and plans the same chunks again.
// The following pass still uses one connection.
func (d *Download) restartFromZero() error {
	d.mu.Lock()
	total := d.Total
	rangeOK := d.RangeOK
	conns := d.Connections
	f := d.file
	d.mu.Unlock()

	if f != nil {
		if err := f.Truncate(0); err != nil {
			return err
		}
		if rangeOK && total > 0 {
			if err := f.Truncate(total); err != nil {
				return err
			}
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.restarted = true
	d.single = true
	d.witnesses = nil
	d.syncedAt = time.Time{} // progress went back: save it at the next update
	if rangeOK {
		d.Chunks = NewPlan(total, conns)
	} else if total > 0 {
		d.Chunks = []*Chunk{{ID: 0, Start: 0, End: total - 1}}
	} else {
		d.Chunks = []*Chunk{{ID: 0, Start: 0, End: -1}}
	}
	d.Status = StatusDownloading
	d.Err = ""
	return nil
}

// rewindLocked forgets progress at and after at. The caller holds d.mu.
func (d *Download) rewindLocked(at int64) {
	if at < 0 {
		at = 0
	}
	d.witnesses = nil
	d.syncedAt = time.Time{} // progress went back: save it at the next update
	for _, c := range d.Chunks {
		c.claimed = false
		if c.End >= 0 && c.End < at {
			continue
		}
		if c.Start >= at {
			c.Done = 0
			continue
		}
		if c.Start+c.Done > at {
			c.Done = at - c.Start
		}
	}
}

// writtenPrefixLocked returns the end of the contiguous stored run that
// starts at from, capped at to. The caller holds d.mu.
func (d *Download) writtenPrefixLocked(from, to int64) int64 {
	off := from
	for off < to {
		owner := d.chunkAtLocked(off)
		if owner == nil {
			break
		}
		have := owner.Start + owner.Done
		if owner.End >= 0 && have > owner.End+1 {
			have = owner.End + 1
		}
		if off >= have {
			break
		}
		if have >= to {
			return to
		}
		off = have
	}
	return off
}

func (d *Download) chunkAtLocked(off int64) *Chunk {
	for _, c := range d.Chunks {
		if c.End < 0 {
			if off >= c.Start {
				return c
			}
			continue
		}
		if off >= c.Start && off <= c.End {
			return c
		}
	}
	return nil
}

func (d *Download) addWitnessLocked(off int64, sample []byte) {
	end := off + int64(len(sample))
	kept := d.witnesses[:0]
	for _, w := range d.witnesses {
		wEnd := w.off + int64(len(w.data))
		if wEnd <= off || w.off >= end {
			kept = append(kept, w)
		}
	}
	d.witnesses = append(kept, witness{off: off, data: append([]byte(nil), sample...)})
}

// mismatchLocked reports the absolute offset of the first byte of buf that
// differs from a witness. The caller holds d.mu.
func (d *Download) mismatchLocked(pos int64, buf []byte) (int64, bool) {
	end := pos + int64(len(buf))
	for _, w := range d.witnesses {
		wEnd := w.off + int64(len(w.data))
		if wEnd <= pos || w.off >= end {
			continue
		}
		from := pos
		if w.off > from {
			from = w.off
		}
		to := end
		if wEnd < to {
			to = wEnd
		}
		for i := from; i < to; i++ {
			if buf[i-pos] != w.data[i-w.off] {
				return i, true
			}
		}
	}
	return 0, false
}

// consumeWitnessLocked drops the parts of every witness that buf just stored.
// The caller holds d.mu.
func (d *Download) consumeWitnessLocked(pos int64, buf []byte) {
	end := pos + int64(len(buf))
	kept := d.witnesses[:0]
	for _, w := range d.witnesses {
		wEnd := w.off + int64(len(w.data))
		if wEnd <= pos || w.off >= end {
			kept = append(kept, w)
			continue
		}
		if w.off < pos {
			kept = append(kept, witness{off: w.off, data: append([]byte(nil), w.data[:pos-w.off]...)})
		}
		if wEnd > end {
			kept = append(kept, witness{off: end, data: append([]byte(nil), w.data[end-w.off:]...)})
		}
	}
	d.witnesses = kept
}

func differAt(off int64, got, want []byte) int64 {
	n := len(got)
	if len(want) < n {
		n = len(want)
	}
	for i := 0; i < n; i++ {
		if got[i] != want[i] {
			return off + int64(i)
		}
	}
	return off
}

// planAlone keeps the contiguous prefix and leaves one chunk for the rest.
// Every connection has stopped, so chunk progress is stable.
func (d *Download) planAlone() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Total <= 0 {
		return
	}
	gap := contiguousDone(d.Chunks, d.Total)
	if gap > d.Total {
		gap = d.Total
	}
	d.Chunks = []*Chunk{{ID: 0, Start: 0, End: d.Total - 1, Done: gap}}
}

// contiguousDone is the first offset, starting at 0, that no chunk has stored.
func contiguousDone(chunks []*Chunk, total int64) int64 {
	off := int64(0)
	for {
		if total > 0 && off >= total {
			return total
		}
		next := off
		for _, c := range chunks {
			if c == nil || c.Start > off {
				continue
			}
			have := c.Start + c.Done
			if c.End >= 0 && have > c.End+1 {
				have = c.End + 1
			}
			if have > next {
				next = have
			}
		}
		if next == off {
			return off
		}
		off = next
	}
}

// MarkFile, when set, records where a finished file came from, as browsers
// do (package quarantine sets the mark of the web on Windows). The program
// sets it; tests leave it nil.
var MarkFile func(path, source, referrer string) error

// origin is the address a file came from and the page that linked to it.
func (d *Download) origin() (source, referrer string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	source = d.FinalURL
	if source == "" {
		source = d.URL
	}
	for k, v := range d.Headers {
		if strings.EqualFold(k, "Referer") {
			referrer = v
		}
	}
	return source, referrer
}

func (d *Download) finish() error {
	d.mu.Lock()
	f := d.file
	dir, name := d.Dir, d.FileName
	d.file = nil
	d.mu.Unlock()

	if f != nil {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	final := filepath.Join(dir, name)
	tmp := final + ".odmpart"
	// Checked before it takes its name, so a file that is not the one
	// asked for never looks finished.
	if err := d.verifyChecksum(tmp); err != nil {
		return err
	}
	if conv := d.convertFile(dir, name); conv != name {
		name = conv
		final = filepath.Join(dir, name)
		tmp = final + ".odmpart"
	}
	if d.isRemoved() {
		return errRemoved
	}
	d.mu.Lock()
	replace := d.replace
	d.mu.Unlock()
	if _, err := os.Stat(final); err == nil && !replace {
		// A file took this name while we downloaded. Keep it and finish
		// under the next free name; this used to delete it.
		alt, err := freeName(dir, name)
		if err != nil {
			return err
		}
		d.mu.Lock()
		d.FileName = alt
		d.mu.Unlock()
		final = filepath.Join(dir, alt)
	}
	// A synchronization download replaces the file it was made from; the old
	// copy stayed in place until the new one was complete.
	if err := renameRetry(tmp, final); err != nil {
		return err
	}
	d.mu.Lock()
	d.replace = false
	d.mu.Unlock()
	if MarkFile != nil {
		source, referrer := d.origin()
		if err := MarkFile(final, source, referrer); err != nil {
			// The mark is a safeguard, not part of the file: a volume
			// without the streams it needs (FAT) does not fail the
			// download. A file that is gone was removed by the scan.
			if _, serr := os.Stat(final); errors.Is(serr, os.ErrNotExist) {
				return fmt.Errorf("removed by the antivirus program or Windows security: %w", err)
			}
		}
	}
	return nil
}

// renameAttempts and renameWait bound how long finish keeps trying to move
// the .odmpart into place. On Windows a file that another program holds
// open (an antivirus scanning the new file, a player with the old copy of a
// synchronized file) cannot be renamed or replaced for that moment.
var (
	renameAttempts = 12
	renameWait     = 250 * time.Millisecond
)

func renameRetry(from, to string) error {
	var err error
	for i := 0; i < renameAttempts; i++ {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		if _, serr := os.Stat(from); serr != nil {
			return err // nothing to move: retrying cannot help
		}
		time.Sleep(renameWait)
	}
	return err
}

// resyncLocked prepares a finished download to be fetched again because the
// file on the server changed (p): the new representation is planned from
// the first byte into a fresh .odmpart, and finish replaces the old file.
// The caller holds d.mu.
func (d *Download) resyncLocked(p *Probe) {
	if p.FinalURL != "" {
		d.FinalURL = p.FinalURL
	}
	d.Total, d.RangeOK = p.Total, p.RangeOK
	d.ETag, d.LastModified = p.ETag, p.LastModified
	d.cookies = p.Cookies
	d.single, d.alone, d.restarted = false, false, false
	d.planLocked(p)
	d.discardPart = true // a leftover .odmpart is not this file
	d.replace = true
	d.Status, d.Err = StatusQueued, ""
}

// maxNameTries bounds the "name (n).ext" search.
const maxNameTries = 1000

// claimName finds the first free name starting from name and creates its
// .odmpart with O_EXCL, so a concurrent download cannot take the same one.
func claimName(dir, name string) (string, *os.File, error) {
	for i := 1; i <= maxNameTries; i++ {
		cand := numberedName(name, i)
		final := filepath.Join(dir, cand)
		if _, err := os.Stat(final); err == nil {
			continue
		}
		f, err := os.OpenFile(final+".odmpart", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		return cand, f, nil
	}
	return "", nil, fmt.Errorf("no free file name for %q in %s", name, dir)
}

// freeName is the first numbered variant of name with neither a file nor
// an .odmpart in dir.
func freeName(dir, name string) (string, error) {
	for i := 2; i <= maxNameTries; i++ {
		cand := numberedName(name, i)
		final := filepath.Join(dir, cand)
		_, e1 := os.Stat(final)
		_, e2 := os.Stat(final + ".odmpart")
		if os.IsNotExist(e1) && os.IsNotExist(e2) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("no free file name for %q in %s", name, dir)
}

// numberedName returns name for n == 1, else "base (n).ext", keeping
// compound archive extensions whole ("x (2).tar.gz", not "x.tar (2).gz").
func numberedName(name string, n int) string {
	if n <= 1 {
		return name
	}
	ext := filepath.Ext(name)
	lower := strings.ToLower(name)
	for _, c := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst"} {
		if strings.HasSuffix(lower, c) {
			ext = name[len(name)-len(c):]
			break
		}
	}
	return fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, ext), n, ext)
}

// Pause stops the running transfer, preserving progress.
func (d *Download) Pause() {
	d.stopConverting() // a conversion stops, the file kept as it came
	d.stop(nil)
}

// abandon stops the download for removal. A live recording, which a Pause
// finishes into a file, then assembles nothing (see recordLive).
//
// It also cancels the run's abortCtx, under which a recording that was
// already stopped may still be assembling: a context cause cannot do that,
// as the first cause (the Stop) is the one kept.
func (d *Download) abandon() {
	d.mu.Lock()
	d.removed = true
	abort := d.abort
	d.mu.Unlock()
	if abort != nil {
		abort()
	}
	d.stop(errRemoved)
}

// isRemoved reports whether abandon was called.
func (d *Download) isRemoved() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.removed
}

// assemblyContext is the context a recording assembles under after it was
// stopped: cancelled only by removal.
func (d *Download) assemblyContext() context.Context {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.abortCtx == nil {
		return context.Background()
	}
	return d.abortCtx
}

func (d *Download) stop(cause error) {
	d.mu.Lock()
	cancel := d.cancel
	if cancel == nil {
		d.pauseReq = true
	}
	d.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

// waitIdle waits up to timeout for a running Start to return, so its
// files are closed before someone deletes them (Windows refuses to delete
// open files).
func (d *Download) waitIdle(timeout time.Duration) {
	d.mu.Lock()
	done := d.runDone
	d.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// Sample recomputes the transfer speed; call roughly once per second.
func (d *Download) Sample() {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	done := d.doneLocked()
	if !d.lastAt.IsZero() {
		dt := now.Sub(d.lastAt).Seconds()
		if dt > 0 {
			d.speed = int64(float64(done-d.lastDone) / dt)
			if d.speed < 0 { // a stream drops a failed segment's bytes
				d.speed = 0
			}
		}
	}
	d.lastDone, d.lastAt = done, now
}

// State serialises the durable parts of a download.
type State struct {
	ID           string            `json:"id"`
	URL          string            `json:"url"`
	FinalURL     string            `json:"final_url"`
	FileName     string            `json:"file_name"`
	Dir          string            `json:"dir"`
	BaseDir      string            `json:"base_dir,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	Connections  int               `json:"connections"`
	SpeedLimit   int64             `json:"speed_limit,omitempty"`
	OpenWhenDone bool              `json:"open_when_done,omitempty"`
	Total        int64             `json:"total"`
	RangeOK      bool              `json:"range_ok"`
	ETag         string            `json:"etag,omitempty"`
	LastModified string            `json:"last_modified,omitempty"`
	Single       bool              `json:"single,omitempty"`
	// Restarted: the single connection disagreed too, and the partial file
	// was discarded once already.
	Restarted      bool        `json:"restarted,omitempty"`
	Alone          bool        `json:"alone,omitempty"`
	Replace        bool        `json:"replace,omitempty"`
	CategoryName   string      `json:"category_name,omitempty"`
	Queue          string      `json:"queue,omitempty"`
	Description    string      `json:"description,omitempty"`
	Order          int         `json:"order,omitempty"`
	Checksum       string      `json:"checksum,omitempty"`
	Convert        string      `json:"convert,omitempty"`
	ConvertNote    string      `json:"convert_note,omitempty"`
	ConvertError   string      `json:"convert_error,omitempty"`
	ConvertedFrom  int64       `json:"converted_from,omitempty"`
	ConvertedTo    int64       `json:"converted_to,omitempty"`
	ConvertEncoder string      `json:"convert_encoder,omitempty"`
	Status         Status      `json:"status"`
	Err            string      `json:"error,omitempty"`
	Chunks         []*Chunk    `json:"chunks"`
	Stream         *StreamJob  `json:"stream,omitempty"`
	Site           *SiteJob    `json:"site,omitempty"`
	Torrent        *TorrentJob `json:"torrent,omitempty"`
	CreatedAt      time.Time   `json:"created_at"`
	UpdatedAt      time.Time   `json:"updated_at"`
}

// State snapshots the download for persistence.
func (d *Download) State() State {
	d.mu.Lock()
	defer d.mu.Unlock()
	chunks := make([]*Chunk, len(d.Chunks))
	for i, c := range d.Chunks {
		cc := *c
		cc.claimed = false
		chunks[i] = &cc
	}
	var stream *StreamJob
	if d.Stream != nil {
		sj := *d.Stream
		sj.Counts = append([]int(nil), d.Stream.Counts...)
		sj.Done = d.streamDone
		stream = &sj
	}
	var site *SiteJob
	if d.Site != nil {
		sj := *d.Site
		sj.Done = d.streamDone
		site = &sj
	}
	var tor *TorrentJob
	if d.Torrent != nil {
		tj := *d.Torrent
		tj.Files = append([]TorrentFile(nil), d.Torrent.Files...)
		tj.Done = d.streamDone
		tor = &tj
	}
	status := d.Status
	if status == StatusDownloading {
		status = StatusPaused
	}
	return State{
		ID: d.ID, URL: d.URL, FinalURL: d.FinalURL, FileName: d.FileName, Dir: d.Dir,
		BaseDir: d.BaseDir, Headers: d.Headers, Connections: d.Connections, SpeedLimit: d.SpeedLimit,
		OpenWhenDone: d.OpenWhenDone, CategoryName: d.CategoryName,
		Queue: d.Queue, Description: d.Description, Order: d.Order, Checksum: d.Checksum,
		Convert: d.Convert, ConvertNote: d.ConvertNote, ConvertError: d.ConvertError,
		ConvertedFrom: d.ConvertedFrom, ConvertedTo: d.ConvertedTo, ConvertEncoder: d.ConvertEncoder,
		Total: d.Total, RangeOK: d.RangeOK, ETag: d.ETag, LastModified: d.LastModified,
		Single: d.single, Restarted: d.restarted, Alone: d.alone, Replace: d.replace, Status: status, Err: d.Err,
		Chunks: chunks, Stream: stream, Site: site, Torrent: tor, CreatedAt: d.CreatedAt, UpdatedAt: time.Now(),
	}
}

// Restore rebuilds a download from persisted state.
func Restore(s State, client *http.Client) *Download {
	if s.Connections <= 0 {
		s.Connections = DefaultConnections
	}
	d := New(s.ID, s.URL, s.Dir, s.Connections, s.Headers, s.SpeedLimit, client)
	d.mu.Lock()
	d.FinalURL = s.FinalURL
	d.FileName = s.FileName
	if s.BaseDir != "" {
		d.BaseDir = s.BaseDir
	}
	d.Dir = s.Dir
	d.Total = s.Total
	d.RangeOK = s.RangeOK
	d.ETag = s.ETag
	d.LastModified = s.LastModified
	d.single = s.Single
	d.alone = s.Alone
	d.restarted = s.Restarted
	d.replace = s.Replace
	d.OpenWhenDone = s.OpenWhenDone
	d.CategoryName = s.CategoryName
	d.Queue = s.Queue
	d.Description = s.Description
	d.Order = s.Order
	d.Checksum = s.Checksum
	d.Convert, d.ConvertNote, d.ConvertError = s.Convert, s.ConvertNote, s.ConvertError
	d.ConvertedFrom, d.ConvertedTo, d.ConvertEncoder = s.ConvertedFrom, s.ConvertedTo, s.ConvertEncoder
	d.Chunks = s.Chunks
	d.Stream = s.Stream
	if s.Stream != nil {
		d.streamDone = s.Stream.Done
		if s.Status == StatusComplete {
			d.streamDone = s.Total
		}
	}
	d.Site = s.Site
	if s.Site != nil {
		d.streamDone = s.Site.Done
		if s.Status == StatusComplete {
			d.streamDone = s.Total
		}
	}
	d.Torrent = s.Torrent
	if s.Torrent != nil {
		d.streamDone = s.Torrent.Done
		if s.Status == StatusComplete {
			d.streamDone = s.Total
		}
	}
	d.Err = s.Err
	d.CreatedAt = s.CreatedAt
	if !s.UpdatedAt.IsZero() {
		d.UpdatedAt = s.UpdatedAt // shown as "Last attempt"; New set it to now
	}
	switch s.Status {
	case StatusComplete:
		d.Status = StatusComplete
	case StatusError:
		d.Status = StatusError
	default:
		d.Status = StatusPaused
	}
	for _, c := range d.Chunks {
		c.claimed = false
	}
	d.mu.Unlock()
	return d
}

// Info projects the download for the API/UI.
func (d *Download) Info() Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.infoLocked()
}

// category is the download's category: the one chosen for it while that
// still exists, else the one its file name falls under. The caller holds
// d.mu.
func (d *Download) category() string {
	if d.CategoryName != "" && knownCategory(d.CategoryName) {
		return d.CategoryName
	}
	if d.Torrent != nil {
		// A torrent may be a folder: its largest file says what it is.
		if name := d.Torrent.largest(); name != "" {
			return Category(name)
		}
	}
	return Category(d.FileName)
}

func (d *Download) infoLocked() Info {
	done := d.doneLocked()
	var pct float64
	if d.Total > 0 {
		pct = float64(done) / float64(d.Total) * 100
	}
	chunks := make([]ChunkInfo, 0, len(d.Chunks))
	active := 0
	for _, c := range d.Chunks {
		state := "Waiting"
		switch {
		case c.Complete():
			state = "Complete"
		case c.claimed:
			state = "Receiving…"
			active++
		}
		chunks = append(chunks, ChunkInfo{
			ID: c.ID, Start: c.Start, End: c.End, Done: c.Done,
			Remaining: c.Remaining(), Complete: c.Complete(), State: state,
		})
	}
	path := ""
	if d.FileName != "" {
		path = d.pathLocked()
	}
	stream := ""
	if d.Stream != nil {
		stream = string(d.Stream.Kind)
	}
	return Info{
		ID: d.ID, URL: d.URL, FinalURL: d.FinalURL, FileName: d.FileName, FilePath: path,
		Dir: d.Dir, Status: d.Status, Error: d.Err, Total: d.Total, Done: done,
		Progress: pct, Speed: d.speed, Connections: d.Connections, Active: active,
		RangeOK: d.RangeOK, Category: d.category(), Queue: d.Queue, Description: d.Description, Order: d.Order, Chunks: chunks,
		SpeedLimit: d.SpeedLimit, OpenWhenDone: d.OpenWhenDone,
		Checksum: d.Checksum, Verifying: d.verifying,
		Convert: d.Convert, Converting: d.convState, ConvertProgress: d.convProgress,
		ConvertNote: d.ConvertNote, ConvertError: d.ConvertError,
		ConvertedFrom: d.ConvertedFrom, ConvertedTo: d.ConvertedTo, ConvertEncoder: d.ConvertEncoder,
		Stream: stream, Segments: d.streamSegs, SegmentsDone: d.streamHave,
		Live:    d.Stream != nil && d.Stream.Live,
		Site:    d.Site != nil,
		Torrent: d.Torrent != nil,
		Peers:   d.peers, Seeds: d.seeds, UploadSpeed: d.uploadSpeed,
		Seeding: d.Torrent != nil && d.Torrent.Seeding,
		Uploaded: func() int64 {
			if d.Torrent == nil {
				return 0
			}
			return d.Torrent.Uploaded
		}(),
		CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt,
	}
}

// doneBytes is the number of bytes received so far.
func (d *Download) doneBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.doneLocked()
}

func (d *Download) doneLocked() int64 {
	done := d.streamDone
	for _, c := range d.Chunks {
		done += c.Done
	}
	return done
}

func (d *Download) allCompleteLocked() bool {
	if len(d.Chunks) == 0 {
		return false
	}
	for _, c := range d.Chunks {
		if !c.Complete() {
			return false
		}
	}
	return true
}

func (d *Download) fail(err error) {
	d.mu.Lock()
	d.Status = StatusError
	d.Err = err.Error()
	d.mu.Unlock()
}

func (d *Download) notify(force bool) {
	d.mu.Lock()
	d.UpdatedAt = time.Now()
	d.mu.Unlock()
	if d.onUpdate == nil {
		return
	}
	d.mu.Lock()
	if !force && time.Since(d.notifyAt) < 250*time.Millisecond {
		d.mu.Unlock()
		return
	}
	d.notifyAt = time.Now()
	d.mu.Unlock()
	d.onUpdate(d, !force)
}

// syncEvery is how often a running download's progress is saved. Its file
// is flushed to the disk first, so the saved state never counts bytes that
// were still in the system's cache when the power went: a resume after
// that would trust them and leave runs of zeros in the file.
const syncEvery = 5 * time.Second

// fsync flushes a file to the disk. Tests replace it.
var fsync = (*os.File).Sync

// persist hands save the state to keep. When the file has bytes not yet
// flushed to the disk it flushes them first, and the state is taken before
// that, so it counts only bytes that were written before the flush. A
// progress update is not saved until the next flush is due (syncEvery),
// nor while another save of the download runs. One save runs at a time, so
// the last one written is the newest state.
func (d *Download) persist(progress bool, save func(State)) {
	if !progress {
		d.saveMu.Lock()
	} else if !d.saveMu.TryLock() {
		return
	}
	defer d.saveMu.Unlock()
	d.mu.Lock()
	f := d.file
	flush := f != nil && d.unsynced
	if flush && progress && time.Since(d.syncedAt) < syncEvery {
		d.mu.Unlock()
		return
	}
	if flush {
		d.unsynced = false // bytes written from now on wait for the next flush
	}
	d.mu.Unlock()
	st := d.State()
	if flush {
		if err := fsync(f); err != nil {
			d.mu.Lock()
			d.unsynced = true
			d.mu.Unlock()
			return
		}
		d.mu.Lock()
		d.syncedAt = time.Now()
		d.mu.Unlock()
	}
	save(st)
}

func cookieHeader(cookies []*http.Cookie) string {
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// pathLocked is where the download's file is: its .odmpart until it is
// complete, but for a torrent whose files have their place (TorrentJob.Final).
func (d *Download) pathLocked() string {
	p := filepath.Join(d.Dir, d.FileName)
	if d.Status != StatusComplete && (d.Torrent == nil || !d.Torrent.Final) {
		p += ".odmpart"
	}
	return p
}
