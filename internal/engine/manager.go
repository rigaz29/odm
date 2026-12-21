package engine

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"odm/internal/osutil"
)

// Manager owns every download, the concurrency limit, settings and persistence.
type Manager struct {
	mu        sync.Mutex
	downloads map[string]*Download
	order     []string
	running   map[string]bool
	active    int
	client    *http.Client
	store     *Store
	settings  Settings
	setPath   string
	limiter   *Limiter
	onChange  func()
	onAction  func(Action)
	queueSeq  map[string]int
	ctx       context.Context

	// queueRun holds queues started with StartQueue. Only those run their
	// items one at a time in queue order; a download added with "start now"
	// still just competes for the global Concurrent slots.
	queueRun map[string]bool
	// drained lists started queues that ran out of work on its own (not via
	// StopQueue); whenDone consumes it so each queue's actions fire once.
	drained []string
	// pendingEnd is the strongest exit/shutdown request from finished queues,
	// held until no queue is running any more.
	pendingEnd string
	// attempts counts scheduler retries per download in a started queue.
	attempts map[string]int
	// startupDone makes "start on ODM startup" fire once even though both
	// Begin and Start run at launch.
	startupDone bool
	// limitWin is the rolling byte log for DownloadLimits; limitHit blocks
	// new transfers while the window is over the cap.
	limitWin  []limitSample
	limitLast map[string]int64
	limitHit  bool
	// schedFired remembers the day each scheduler action last ran, so a
	// one-minute HH:MM window triggers it once rather than on every tick.
	schedFired map[string]string
	// saveMu orders state writes against removal, so a download removed
	// while its last update is being saved is not written back. It is taken
	// before mu.
	saveMu sync.Mutex
	// setMu serialises writes of settings.json. It is taken before mu.
	setMu sync.Mutex
	// authz answers authentication challenges for requests the manager
	// sends itself (the Add window's probe, a new address, grabber pages).
	authz *authorizer
	// repeatFrom holds when each queue was last started, for queues that
	// start again every so many minutes; a stopped queue has no entry.
	repeatFrom map[string]time.Time
	// syncing counts the checks running for synchronization queues, which
	// keep their queue running until they are done.
	syncing map[string]int
}

// NewManager builds a manager from persisted settings.
func NewManager(settings Settings, settingsPath string) *Manager {
	settings = settings.clone()
	settings.normalize(settings.Dir)
	setUserAgent(settings.UserAgent)
	setCategories(settings.CategoryDefs)
	setFFmpegPath(settings.FFmpegPath)
	setConvertQuality(settings.ConvertQuality)
	setYtDlpPath(settings.YtDlpPath)
	setYtDlpCookies(settings.YtDlpCookies)
	setTorrentSettings(settings.Torrent)
	m := &Manager{
		downloads: map[string]*Download{},
		running:   map[string]bool{},
		queueSeq:  map[string]int{},
		queueRun:  map[string]bool{},
		attempts:  map[string]int{},
		limitLast: map[string]int64{},
		client:    buildClient(settings),
		settings:  settings,
		setPath:   settingsPath,
		limiter:   NewLimiter(settings.EffectiveSpeedLimit()),

		schedFired: map[string]string{},
		repeatFrom: map[string]time.Time{},
		syncing:    map[string]int{},
	}
	m.authz = newAuthorizer(m.credentials)
	return m
}

// SystemProxy picks the proxy when ODM's options set none. It defaults to the
// environment variables; the desktop entry point replaces it with a resolver
// that also reads the OS setting, keeping this package free of OS bindings.
// Set it before NewManager.
var SystemProxy = http.ProxyFromEnvironment

// headerTimeout bounds the wait for response headers on every request the
// shared client sends: probes, playlists, keys, grabber pages and
// transfers. A variable so tests can shorten it.
var headerTimeout = 30 * time.Second

// buildClient creates an HTTP client honouring the configured proxy. Every
// network wait is bounded: without that, a server that accepts the
// connection and never answers kept a probe, and the download behind it,
// waiting forever.
func buildClient(s Settings) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       30 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	switch s.Proxy.Mode {
	case ProxyNone:
		// Direct by choice; a nil Proxy also ignores HTTPS_PROXY.
	case ProxyHTTP, ProxySOCKS5:
		if strings.TrimSpace(s.Proxy.Host) == "" {
			transport.Proxy = SystemProxy
			break
		}
		host := net.JoinHostPort(strings.TrimSpace(s.Proxy.Host), strconv.Itoa(s.Proxy.Port))
		// net/http dials socks5 URLs itself, so one field covers both.
		pu := &url.URL{Scheme: s.Proxy.Mode, Host: host}
		if s.Proxy.User != "" {
			pu.User = url.UserPassword(s.Proxy.User, s.Proxy.Pass)
		}
		transport.Proxy = http.ProxyURL(pu)
	default:
		// ProxySystem. Leaving Proxy nil here was the old behaviour, which
		// ignored even HTTPS_PROXY, so downloads failed behind a proxy.
		transport.Proxy = SystemProxy
	}
	return &http.Client{Transport: transport}
}

// segmentTransport is a copy of base that speaks only HTTP/1.1.
// Several range requests on one HTTP/2 connection share a single socket, so
// a segmented download uses one HTTP/1.1 socket per connection instead.
// A nil base starts from an empty transport.
func segmentTransport(base *http.Transport) *http.Transport {
	var t *http.Transport
	if base == nil {
		t = &http.Transport{}
	} else {
		t = base.Clone()
	}
	t.ForceAttemptHTTP2 = false
	// A non-nil empty map turns off automatic HTTP/2.
	t.TLSNextProto = map[string]func(authority string, c *tls.Conn) http.RoundTripper{}
	// The first request on base made net/http add "h2" to its TLS config's
	// ALPN list, and Clone copies that config. Still offered, it let an
	// HTTP/2 server choose h2 on a connection this transport reads as
	// HTTP/1.1, and every segmented HTTPS download from it failed.
	if t.TLSClientConfig != nil {
		var protos []string
		for _, p := range t.TLSClientConfig.NextProtos {
			if p != "h2" {
				protos = append(protos, p)
			}
		}
		t.TLSClientConfig.NextProtos = protos // a fresh slice: base keeps its own
	}
	return t
}

// HTTPClient returns the client downloads use, so other requests (such as
// the update check) go through the same configured proxy.
func (m *Manager) HTTPClient() *http.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.client
}

// ConfigDir is the folder holding settings.json, state and the control
// socket; empty when the manager was built without a settings path.
func (m *Manager) ConfigDir() string {
	if m.setPath == "" {
		return ""
	}
	return filepath.Dir(m.setPath)
}

// connectionsFor is the per-server exception for rawURL's host, else the
// default connection count.
func connectionsFor(st Settings, rawURL string) int {
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		if n := st.HostConnections[strings.ToLower(u.Hostname())]; n > 0 {
			return n
		}
	}
	return st.Connections
}

// SetStore attaches persistence.
func (m *Manager) SetStore(s *Store) { m.store = s }

// SetOnChange registers a callback fired whenever any download changes.
func (m *Manager) SetOnChange(fn func()) { m.onChange = fn }

// Action is something the scheduler asks the host application to do.
type Action struct {
	Kind  string // one of the Action kinds below
	Queue string // queue that triggered it, if any
	Path  string // file to open, for ActionOpen
}

// Scheduler action kinds.
const (
	ActionOpen      = "open"
	ActionExit      = "exit"
	ActionSleep     = "sleep"     // ODM keeps running after the computer wakes
	ActionHibernate = "hibernate" // likewise
	ActionShutdown  = "shutdown"
	ActionLimit     = "limit" // download limit reached; downloads were paused
)

type limitSample struct {
	at    time.Time
	bytes int64
}

// SetActionHandler installs the callback for scheduler actions.
func (m *Manager) SetActionHandler(fn func(Action)) {
	m.mu.Lock()
	m.onAction = fn
	m.mu.Unlock()
}

// queueOf returns a download's queue, defaulting to the main queue.
func queueOf(d *Download) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Queue == "" {
		return DefaultQueue
	}
	return d.Queue
}

func (d *Download) order() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Order
}

// nextOrderLocked hands out the next position within a queue.
func (m *Manager) nextOrderLocked(queue string) int {
	m.queueSeq[queue]++
	return m.queueSeq[queue]
}

// MoveInQueue shifts a download up (-1) or down (+1) inside its queue and
// persists both swapped positions.
func (m *Manager) MoveInQueue(id string, delta int) bool {
	a, b := m.swapInQueue(id, delta)
	if a == nil {
		return false
	}
	// Saved outside m.mu: changed() writes the store and fires callbacks.
	m.changed(a)
	m.changed(b)
	return true
}

func (m *Manager) swapInQueue(id string, delta int) (*Download, *Download) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.downloads[id]
	if d == nil {
		return nil, nil
	}
	q := queueOf(d)
	type sibling struct {
		id    string
		order int
	}
	var sib []sibling
	for _, oid := range m.order {
		od := m.downloads[oid]
		if od == nil || queueOf(od) != q {
			continue
		}
		sib = append(sib, sibling{oid, od.order()})
	}
	sort.SliceStable(sib, func(i, j int) bool { return sib[i].order < sib[j].order })
	idx := -1
	for i := range sib {
		if sib[i].id == id {
			idx = i
			break
		}
	}
	j := idx + delta
	if idx < 0 || j < 0 || j >= len(sib) {
		return nil, nil
	}
	a, b := m.downloads[sib[idx].id], m.downloads[sib[j].id]
	oa, ob := a.order(), b.order()
	a.mu.Lock()
	a.Order = ob
	a.mu.Unlock()
	b.mu.Lock()
	b.Order = oa
	b.mu.Unlock()
	return a, b
}

// Settings returns a copy of the current settings. It shares no map or
// slice with the manager, so the caller may change it freely.
func (m *Manager) Settings() Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings.clone()
}

// NoteExtension records that the browser extension in browser (a name
// such as "chrome", see Settings.ExtensionBrowsers) talked to ODM.
func (m *Manager) NoteExtension(browser string) {
	if browser == "" || len(browser) > 20 || strings.Trim(browser, "abcdefghijklmnopqrstuvwxyz") != "" {
		return // not a name the extension or the native host sends
	}
	st := m.Settings()
	if slices.Contains(st.ExtensionBrowsers, browser) {
		return
	}
	st.ExtensionBrowsers = append(st.ExtensionBrowsers, browser)
	m.UpdateSettings(st)
}

// UpdateSettings validates, persists and applies new settings live.
func (m *Manager) UpdateSettings(next Settings) Settings {
	// normalize edits maps in place; work on a copy so the caller's maps,
	// which may still be the ones an earlier Settings() returned, are left
	// alone.
	next = next.clone()
	m.mu.Lock()
	fallback := m.settings.Dir
	proxyChanged := m.settings.Proxy != next.Proxy
	next.normalize(fallback)
	m.settings = next
	var existing []*Download
	if proxyChanged {
		m.client = buildClient(next)
		for _, d := range m.downloads {
			existing = append(existing, d)
		}
	}
	client := m.client
	m.mu.Unlock()
	// Downloads already in the list keep their client otherwise, so a new
	// proxy would only reach them after ODM restarts.
	for _, d := range existing {
		d.setClient(client)
	}

	m.limiter.SetRate(next.EffectiveSpeedLimit())
	setTorrentSettings(next.Torrent)
	if b := Torrents; b != nil {
		b.Reconfigure()
	}
	setUserAgent(next.UserAgent)
	setCategories(next.CategoryDefs)
	setFFmpegPath(next.FFmpegPath)
	setConvertQuality(next.ConvertQuality)
	setYtDlpPath(next.YtDlpPath)
	setYtDlpCookies(next.YtDlpCookies)
	if next.YtDlpCookies != CookiesFromExtension {
		forgetSiteCookies()
	}
	m.saveSettings()
	m.fire()
	return next.clone()
}

// saveSettings writes the settings as they are when it runs. Writers take
// turns, so two saves cannot interleave in the file and the last one to
// write holds the newest settings.
func (m *Manager) saveSettings() {
	if m.setPath == "" {
		return
	}
	m.setMu.Lock()
	defer m.setMu.Unlock()
	m.mu.Lock()
	cur := m.settings // never changed in place once published
	m.mu.Unlock()
	_ = SaveSettings(m.setPath, cur)
}

// SetSpeedLimiter switches the global speed limiter on or off. A
// bytesPerSecond above 0 also sets the limit; 0 keeps the one saved.
func (m *Manager) SetSpeedLimiter(on bool, bytesPerSecond int64) Settings {
	next := m.Settings()
	next.LimiterOff = !on
	if bytesPerSecond > 0 {
		next.SpeedLimit = bytesPerSecond
	}
	return m.UpdateSettings(next)
}

// NoteSaveFolder records dir as the folder last chosen in the New Download
// window. Settings are written only when the folder offered next changes.
func (m *Manager) NoteSaveFolder(dir string) {
	dir = strings.TrimSpace(dir)
	st := m.Settings()
	if st.NoRememberDir || dir == "" || dir == st.SaveFolder() {
		return
	}
	st.LastDir = dir
	m.UpdateSettings(st)
}

// NoteConvert remembers the New Download window's Convert choice, which
// it offers next time.
func (m *Manager) NoteConvert(on bool) {
	st := m.Settings()
	if st.AddConvert == on {
		return
	}
	st.AddConvert = on
	m.UpdateSettings(st)
}

// credentials returns the stored Basic credentials for a host, if any.
func (m *Manager) credentials(host string) (string, string, bool) {
	host = loginHost(host)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.settings.Logins {
		if loginHost(l.Host) == host && host != "" && l.User != "" {
			return l.User, l.Pass, true
		}
	}
	return "", "", false
}

// loginHost reduces a site login's host as typed ("https://Example.com/",
// "example.com:8080") to the host name requests are matched by.
func loginHost(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndexByte(s, '@'); i >= 0 {
		s = s[i+1:]
	}
	if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	return strings.Trim(strings.TrimSuffix(s, "."), "[]")
}

/* ---------- queues ---------- */

// Queues returns the known queue names.
func (m *Manager) Queues() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.settings.Queues))
	copy(out, m.settings.Queues)
	return out
}

// AddQueue registers a new queue name.
func (m *Manager) AddQueue(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	m.mu.Lock()
	for _, q := range m.settings.Queues {
		if strings.EqualFold(q, name) {
			m.mu.Unlock()
			return false
		}
	}
	next := m.settings.clone()
	next.Queues = append(next.Queues, name)
	m.settings = next
	m.mu.Unlock()
	m.saveSettings()
	m.fire()
	return true
}

// MoveToQueue reassigns a download to another queue.
func (m *Manager) MoveToQueue(id, queue string) bool {
	d := m.get(id)
	if d == nil {
		return false
	}
	m.mu.Lock()
	queue = m.settings.canonicalQueue(queue)
	m.mu.Unlock()
	d.mu.Lock()
	d.Queue = queue
	d.mu.Unlock()
	m.changed(d)
	return true
}

// RemoveQueue deletes a queue and its schedule, moving its downloads to the
// main queue. The main queue cannot be removed.
func (m *Manager) RemoveQueue(name string) bool {
	if strings.EqualFold(name, DefaultQueue) {
		return false
	}
	m.mu.Lock()
	idx := -1
	for i, q := range m.settings.Queues {
		if strings.EqualFold(q, name) {
			idx = i
		}
	}
	if idx < 0 {
		m.mu.Unlock()
		return false
	}
	name = m.settings.Queues[idx]
	next := m.settings.clone()
	next.Queues = append(next.Queues[:idx], next.Queues[idx+1:]...)
	delete(next.Schedules, name)
	m.settings = next
	delete(m.queueRun, name)
	delete(m.repeatFrom, name)
	var moved []*Download
	for _, d := range m.downloads {
		if strings.EqualFold(queueOf(d), name) {
			moved = append(moved, d)
		}
	}
	m.mu.Unlock()
	for _, d := range moved {
		d.mu.Lock()
		d.Queue = DefaultQueue
		d.mu.Unlock()
		m.changed(d)
	}
	m.saveSettings()
	m.fire()
	return true
}

// StartQueue resumes every unfinished download of a queue ("*" = all queues)
// and runs each started queue sequentially, in queue order.
func (m *Manager) StartQueue(name string) { m.startQueueAt(name, time.Now()) }

// startQueueAt is StartQueue at now, which also begins (or continues) the
// repeat cycle of a queue set to start again every so many minutes.
func (m *Manager) startQueueAt(name string, now time.Time) {
	m.mu.Lock()
	for _, q := range m.settings.Queues {
		if queueMatches(q, name) {
			m.repeatFrom[q] = now
		}
	}
	ids := append([]string(nil), m.order...)
	scheds := m.settings.Schedules
	m.mu.Unlock()
	var matched []*Download
	toCheck := map[string][]*Download{} // finished files of sync queues
	for _, id := range ids {
		d := m.get(id)
		if d == nil {
			continue
		}
		d.mu.Lock()
		match := queueMatches(d.Queue, name)
		done, stream := d.Status == StatusComplete, d.Stream != nil || d.Site != nil || d.Torrent != nil
		d.mu.Unlock()
		q := queueOf(d)
		switch {
		case !match:
		case !done:
			matched = append(matched, d)
		case scheds[q].Sync && !stream:
			toCheck[q] = append(toCheck[q], d)
		}
	}
	// Mark queues as running only when they actually have work; an empty
	// queue would otherwise count as instantly drained and could trigger the
	// completion action on some unrelated finish later.
	m.mu.Lock()
	for _, d := range matched {
		m.queueRun[queueOf(d)] = true
		delete(m.attempts, d.ID)
	}
	for q := range toCheck {
		m.queueRun[q] = true
		m.syncing[q]++
	}
	ctx := m.ctx
	m.mu.Unlock()
	for _, d := range matched {
		m.resume(d)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for q, list := range toCheck {
		go m.syncQueue(ctx, q, list)
	}
}

// syncQueue checks the finished files of a synchronization queue against
// the server, one at a time, and queues each that changed to be fetched
// again. The queue keeps running until the check is done.
func (m *Manager) syncQueue(ctx context.Context, q string, list []*Download) {
	defer func() {
		m.mu.Lock()
		m.syncing[q]--
		if m.syncing[q] <= 0 {
			delete(m.syncing, q)
		}
		m.mu.Unlock()
		m.pump()
		m.whenDone()
	}()
	for _, d := range list {
		if ctx.Err() != nil || !m.isRunning(q) { // stopped meanwhile
			return
		}
		if m.get(d.ID) != d {
			continue // removed meanwhile
		}
		changed := m.syncCheck(ctx, d)
		m.changed(d)
		if changed {
			m.pump() // start fetching it while the others are checked
		}
	}
}

// syncCheck compares a finished download with the file on the server and,
// when that changed, queues the download to be fetched again. A file the
// server cannot be asked about now is left as it is.
func (m *Manager) syncCheck(ctx context.Context, d *Download) bool {
	d.mu.Lock()
	rawURL, headers := d.URL, d.Headers
	etag, modified, total := d.ETag, d.LastModified, d.Total
	d.mu.Unlock()
	p, err := inspectWith(ctx, d.httpClient(), rawURL, headers, d.authorizer())
	d.mu.Lock()
	defer d.mu.Unlock()
	d.UpdatedAt = time.Now() // shown as the last attempt
	if err != nil || d.Status != StatusComplete || !serverFileChanged(etag, modified, total, p) {
		return false
	}
	d.resyncLocked(p)
	return true
}

// serverFileChanged reports whether p describes a different file from the
// one stored: a different ETag, else a different Last-Modified, else a
// different size. Without any of those to compare, the file is taken as
// unchanged rather than fetched again on every check.
func serverFileChanged(etag, modified string, total int64, p *Probe) bool {
	switch {
	case etag != "" && p.ETag != "":
		return etag != p.ETag
	case modified != "" && p.LastModified != "":
		return modified != p.LastModified
	case total > 0 && p.Total > 0:
		return total != p.Total
	}
	return false
}

// StopQueue pauses the active downloads of a queue. A stopped queue is not
// "done", so it never triggers the completion action.
func (m *Manager) StopQueue(name string) {
	m.mu.Lock()
	for q := range m.queueRun {
		if queueMatches(q, name) {
			delete(m.queueRun, q)
		}
	}
	for q := range m.repeatFrom { // a stopped queue stops repeating
		if queueMatches(q, name) {
			delete(m.repeatFrom, q)
		}
	}
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	for _, id := range ids {
		d := m.get(id)
		if d == nil {
			continue
		}
		d.mu.Lock()
		match := queueMatches(d.Queue, name)
		d.mu.Unlock()
		if match {
			m.Pause(id)
		}
	}
}

func queueMatches(downloadQueue, want string) bool {
	if want == "" || want == "*" {
		return true
	}
	q := downloadQueue
	if q == "" {
		q = DefaultQueue
	}
	return strings.EqualFold(q, want)
}

/* ---------- export / import ---------- */

// Export serialises the download list as JSON.
func (m *Manager) Export() ([]byte, error) {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	states := make([]State, 0, len(ids))
	for _, id := range ids {
		if d := m.get(id); d != nil {
			states = append(states, d.State())
		}
	}
	return json.MarshalIndent(states, "", "  ")
}

// Import merges a previously exported list, returning how many were added.
func (m *Manager) Import(data []byte) (int, error) {
	var states []State
	if err := json.Unmarshal(data, &states); err != nil {
		return 0, err
	}
	added := 0
	for _, st := range states {
		if st.URL == "" {
			continue
		}
		if !validID(st.ID) {
			st.ID = newID()
		}
		m.mu.Lock()
		_, exists := m.downloads[st.ID]
		stt := m.settings
		m.mu.Unlock()
		if exists {
			continue
		}
		importState(&st, stt)
		st.Queue = stt.canonicalQueue(st.Queue)
		d := Restore(st, nil) // the client is set when it joins the list
		d.Categories = stt.Categories
		d.SetCategoryDirs(stt.CategoryDirs)
		d.SetLimiter(m.limiter)
		d.SetAuthLookup(m.credentials)
		d.SetOnUpdate(m.updated)
		d.twin = m.torrentTwin

		m.mu.Lock()
		// Under mu, so a proxy change cannot slip in between: d is not
		// in the list yet, so UpdateSettings would not reach it.
		d.client = m.client
		// Imported positions come from another list and would collide
		// with this one's; imported downloads join the end of their queue.
		d.Order = m.nextOrderLocked(queueOf(d))
		m.downloads[d.ID] = d
		m.order = append(m.order, d.ID)
		m.mu.Unlock()
		m.changed(d)
		added++
	}
	m.pump()
	return added, nil
}

// importState makes a download of an exported list one to fetch anew. The
// list is a file anyone can write, and its progress counted bytes in an
// .odmpart of another computer, or of an earlier download: kept, resuming
// "finished" at once with a file of zeros. Its names and folders are not
// trusted either, as they become paths on this computer.
func importState(st *State, s Settings) {
	st.Status, st.Err = StatusPaused, ""
	st.FileName = SanitizeName(st.FileName)
	st.Dir, st.BaseDir = importDirs(st.Dir, st.BaseDir, s)
	// What the server was found to send belongs to that file too; the
	// first probe finds it again.
	st.FinalURL, st.Total, st.RangeOK, st.ETag, st.LastModified = "", 0, false, "", ""
	st.Single, st.Restarted, st.Alone, st.Replace = false, false, false, false
	st.Chunks = nil
	if j := st.Stream; j != nil {
		j.Done, j.Counts, j.Recording = 0, nil, false
	}
	if j := st.Site; j != nil {
		j.Done, j.Claimed = 0, false
	}
	if j := st.Torrent; j != nil {
		j.Name = SanitizeName(j.Name)
		j.Done, j.Seeding, j.Uploaded, j.SeedTime, j.Final = 0, false, 0, 0, false
		nameFiles(j.Files) // a file's place comes from its path, made safe again
	}
}

// importDirs keeps an imported download's folders where ODM saves on this
// computer: in the download folder, the folder last chosen or a category's
// folder. Another one (a folder of another computer, or one a list names to
// put a program in the Startup folder) becomes the download folder.
func importDirs(dir, base string, s Settings) (string, string) {
	roots := []string{s.Dir, s.LastDir}
	for _, d := range s.CategoryDirs {
		roots = append(roots, d)
	}
	inside := func(p string) bool {
		if p == "" || !filepath.IsAbs(p) {
			return false
		}
		for _, root := range roots {
			if strings.TrimSpace(root) == "" {
				continue
			}
			rel, err := filepath.Rel(root, p)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
				return true
			}
		}
		return false
	}
	if !inside(base) {
		base = ""
	}
	if !inside(dir) {
		dir = s.Dir
	}
	return dir, base
}

// validID reports whether id can name a download's files (its state, its
// .torrent and resume data): letters, digits, '-' and '_' only.
func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

/* ---------- lifecycle ---------- */

// Restore loads persisted downloads into the manager.
func (m *Manager) Restore(states []State) {
	// The store lists state files by name, which is a random ID; the list
	// shows downloads in the order they were added.
	sorted := append([]State(nil), states...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].CreatedAt.Before(sorted[j].CreatedAt)
	})
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, st := range sorted {
		st.Queue = m.settings.canonicalQueue(st.Queue)
		d := Restore(st, m.client)
		d.Categories = m.settings.Categories
		d.SetCategoryDirs(m.settings.CategoryDirs)
		d.SetLimiter(m.limiter)
		d.SetAuthLookup(m.credentials)
		d.SetOnUpdate(m.updated)
		d.twin = m.torrentTwin
		m.claimOrderLocked(d)
		m.downloads[d.ID] = d
		m.order = append(m.order, d.ID)
	}
}

// claimOrderLocked gives d a queue position if it has none, and keeps the
// queue's counter past the position it has. A restored or imported download
// keeps its position; without this, the next new download in that queue
// was handed the same number and the run order became a tie.
func (m *Manager) claimOrderLocked(d *Download) {
	q := queueOf(d)
	if d.Order == 0 {
		d.Order = m.nextOrderLocked(q)
		return
	}
	if d.Order > m.queueSeq[q] {
		m.queueSeq[q] = d.Order
	}
}

// Begin binds the run context, starts any queued downloads and the queues
// set to start with ODM.
func (m *Manager) Begin(ctx context.Context) {
	m.mu.Lock()
	m.ctx = ctx
	first := !m.startupDone
	m.startupDone = true
	var onStartup []string
	if first {
		for q, sc := range m.settings.Schedules {
			if sc.OnStartup {
				onStartup = append(onStartup, q)
			}
		}
	}
	// Torrents that had not seeded enough when ODM closed seed again.
	var seeding []*Download
	for _, d := range m.downloads {
		d.mu.Lock()
		if d.Status == StatusComplete && d.Torrent != nil && d.Torrent.Seeding {
			seeding = append(seeding, d)
		}
		d.mu.Unlock()
	}
	m.mu.Unlock()
	m.pump()
	for _, q := range onStartup {
		m.StartQueue(q)
	}
	for _, d := range seeding {
		go m.seed(d, true)
	}
}

// Start begins the background sampler/pump loop; it blocks until ctx ends.
func (m *Manager) Start(ctx context.Context) {
	m.Begin(ctx)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.sample()
			m.trackLimit(time.Now())
			m.checkSchedule(time.Now())
		}
	}
}

func (m *Manager) sample() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.running))
	for id := range m.running {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	any := false
	for _, id := range ids {
		if d := m.get(id); d != nil {
			d.Sample()
			any = true
		}
	}
	if any {
		m.fire()
	}
}

// AddOptions describes a new download.
type AddOptions struct {
	URL          string
	Dir          string
	Connections  int
	Headers      map[string]string
	SpeedLimit   int64
	Start        bool
	OpenWhenDone bool
	Category     string
	FileName     string
	Queue        string
	Description  string
	// Checksum is the hash the finished file must have, in any form
	// ParseChecksum reads. One it cannot read is ignored: callers check it
	// first to tell the person.
	Checksum string
	// Convert is ConvertHEVC to convert the finished video to H.265 in
	// MP4; "" keeps it as it comes. A torrent ignores it.
	Convert string
	// Stream makes this a segmented (HLS/DASH) download; URL is then the
	// manifest the stream was found at.
	Stream *StreamJob
	// Site makes this a video page that yt-dlp downloads; URL is the page.
	Site *SiteJob
	// Torrent makes this a torrent: URL is then a magnet link (which makes
	// it one by itself), or the address or path of a .torrent file.
	Torrent *TorrentJob
	// TorrentFile and TorrentResume are a .torrent file and resume data
	// read already (the New Download window's look at the torrent), kept
	// for the download so that it need not fetch its metadata again.
	TorrentFile, TorrentResume string
	// StreamQuality is the label of the quality picked before the New
	// Download window opened (in the browser's menu), which the window
	// then selects. "" leaves the window's own choice.
	StreamQuality string
}

// Create queues a download from opts and returns its projection.
func (m *Manager) Create(o AddOptions) Info {
	m.mu.Lock()
	st := m.settings
	m.mu.Unlock()

	dir := o.Dir
	if dir == "" {
		dir = st.Dir
	}
	conns := o.Connections
	if conns <= 0 {
		conns = connectionsFor(st, o.URL)
	}
	queue := st.canonicalQueue(o.Queue)
	d := New(newID(), o.URL, dir, conns, o.Headers, o.SpeedLimit, nil) // client set below
	d.Categories = st.Categories
	d.CategoryName = o.Category
	d.FileName = o.FileName
	d.OpenWhenDone = o.OpenWhenDone
	d.Queue = queue
	d.Description = o.Description
	d.Checksum, _ = ParseChecksum(o.Checksum)
	if o.Convert == ConvertHEVC && o.Torrent == nil && !IsMagnet(o.URL) {
		d.Convert = ConvertHEVC
	}
	if o.Stream != nil {
		sj := *o.Stream
		d.Stream = &sj
	}
	if o.Site != nil {
		sj := *o.Site
		d.Site = &sj
		// yt-dlp reads the page itself; the browser's cookies and agent
		// are not given to it, nor kept.
		d.Headers = nil
	}
	if o.Torrent == nil && IsMagnet(o.URL) {
		o.Torrent = &TorrentJob{}
	}
	if o.Torrent != nil {
		tj := *o.Torrent
		tj.Files = append([]TorrentFile(nil), o.Torrent.Files...)
		if IsMagnet(o.URL) {
			tj.Magnet = strings.TrimSpace(o.URL)
			if d.FileName == "" {
				d.FileName = magnetName(tj.Magnet)
			}
		}
		d.Torrent = &tj
		d.Checksum = "" // a torrent checks every piece itself
	}
	d.SetCategoryDirs(st.CategoryDirs)
	d.SetLimiter(m.limiter)
	d.SetAuthLookup(m.credentials)
	if o.SpeedLimit > 0 {
		d.SetSpeedLimit(o.SpeedLimit)
	}
	if !o.Start {
		d.mu.Lock()
		d.Status = StatusPaused
		d.mu.Unlock()
	}
	d.SetOnUpdate(m.updated)
	d.twin = m.torrentTwin

	m.mu.Lock()
	// Under mu, so a proxy change cannot slip in between: d is not in the
	// list yet, so UpdateSettings would not reach it.
	d.client = m.client
	d.Order = m.nextOrderLocked(queue)
	m.downloads[d.ID] = d
	m.order = append(m.order, d.ID)
	m.mu.Unlock()
	if d.Torrent != nil {
		keepTorrentFile(o.TorrentFile, torrentPath(d.ID, ".torrent"))
		keepTorrentFile(o.TorrentResume, torrentPath(d.ID, ".resume"))
	}
	// Saved now, not only at its first change: a download added stopped
	// ("Download Later") may not change before ODM closes.
	m.changed(d)
	m.pump()
	return d.Info()
}

// keepTorrentFile copies src, when there is one, to dst in TorrentDir.
func keepTorrentFile(src, dst string) {
	if src == "" || TorrentDir == "" {
		return
	}
	data, err := os.ReadFile(src)
	if err != nil || len(data) > MaxTorrentFile {
		return
	}
	if os.MkdirAll(TorrentDir, 0o755) == nil {
		_ = os.WriteFile(dst, data, 0o644)
	}
}

// Torrent returns a copy of the download id's torrent; false when id is not
// a torrent.
func (m *Manager) Torrent(id string) (TorrentJob, bool) {
	d := m.get(id)
	if d == nil {
		return TorrentJob{}, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Torrent == nil {
		return TorrentJob{}, false
	}
	tj := *d.Torrent
	tj.Files = append([]TorrentFile(nil), d.Torrent.Files...)
	return tj, true
}

// TorrentDetail is the download id's pieces and files while it runs or
// seeds; false otherwise.
func (m *Manager) TorrentDetail(ctx context.Context, id string) (TorrentDetail, bool) {
	b := Torrents
	d := m.get(id)
	if b == nil || d == nil {
		return TorrentDetail{}, false
	}
	d.mu.Lock()
	live := d.Torrent != nil && (d.Status == StatusDownloading || d.Torrent.Seeding)
	d.mu.Unlock()
	if !live {
		return TorrentDetail{}, false
	}
	det, err := b.Detail(ctx, id)
	return det, err == nil
}

// SetTorrentFiles changes which files of the torrent id download, and how
// soon: prio gives a file, by its index in the torrent, 0 to leave it out or
// PriorityLow, PriorityNormal or PriorityHigh. Files it leaves out keep
// theirs. A complete torrent cannot change, and one file at least stays.
func (m *Manager) SetTorrentFiles(id string, prio map[int]int) error {
	d := m.get(id)
	if d == nil {
		return fmt.Errorf("download not found")
	}
	live, reopen, all, err := d.setFiles(prio)
	if err != nil {
		return err
	}
	if reopen {
		d.reopenTorrent()
		m.changed(d)
		m.pump()
		return nil
	}
	if b := Torrents; b != nil && live {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = b.SetFiles(ctx, id, nil, all)
		cancel()
	}
	m.changed(d)
	return err
}

// SetTorrentSeed gives the torrent id its own seeding target, over the
// Options'; nil follows those again. A seeding torrent goes by it at once;
// one that finished seeding seeds again when the new target wants more.
func (m *Manager) SetTorrentSeed(id string, s *TorrentSeed) error {
	d := m.get(id)
	if d == nil {
		return fmt.Errorf("download not found")
	}
	again, err := d.setSeed(s)
	if err != nil {
		return err
	}
	m.changed(d)
	if again {
		go m.seed(d, true)
	}
	return nil
}

// Probe inspects a URL without creating a download.
func (m *Manager) Probe(ctx context.Context, rawURL string, headers map[string]string) (*Probe, error) {
	return inspectWith(ctx, m.HTTPClient(), strings.TrimSpace(rawURL), headers, m.authz)
}

// SetSpeedLimit applies a per-download cap in bytes/sec.
func (m *Manager) SetSpeedLimit(id string, bytesPerSecond int64) bool {
	d := m.get(id)
	if d == nil {
		return false
	}
	d.SetSpeedLimit(bytesPerSecond)
	if b := Torrents; b != nil && d.Torrent != nil && d.status() == StatusDownloading {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = b.SetLimits(ctx, id, bytesPerSecond, 0)
		cancel()
	}
	m.changed(d)
	return true
}

// SetOpenWhenDone toggles opening the file on completion.
func (m *Manager) SetOpenWhenDone(id string, v bool) bool {
	d := m.get(id)
	if d == nil {
		return false
	}
	d.SetOpenWhenDone(v)
	m.changed(d)
	return true
}

// FindByURL returns a download whose address is rawURL, ignoring
// surrounding spaces and a trailing fragment.
func (m *Manager) FindByURL(rawURL string) (Info, bool) {
	want := sameURLKey(rawURL)
	for _, d := range m.List() {
		if sameURLKey(d.URL) == want {
			return d, true
		}
	}
	return Info{}, false
}

func sameURLKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.IndexByte(raw, '#'); i >= 0 {
		raw = raw[:i]
	}
	return raw
}

// AddAuto adds a download requested without a person confirming it (browser
// hand-off, clipboard, grabber, API). With the DuplicateSkip policy a URL
// already in the list is not added again; the existing entry is returned
// with added=false. A torrent in the list that may still run is kept
// whatever the policy: one runs at a time.
func (m *Manager) AddAuto(o AddOptions) (info Info, added bool) {
	again := m.Settings().DuplicateAuto == DuplicateAgain
	if existing, free, ok := m.FindTorrent(o); ok && (!again || !free) {
		return existing, false
	}
	if !again {
		if existing, ok := m.FindByURL(o.URL); ok {
			return existing, false
		}
	}
	return m.Create(o), true
}

// FindTorrent finds a download of the torrent o would add, by its info
// hashes: a magnet link's, or those of its .torrent file when that is on
// this computer (o.TorrentFile, or a path in o.URL). free reports whether o
// may still be added beside every such download, which is complete and no
// longer seeding, so out of the torrent session. ok is false when there is
// none, or o's hashes are not known (a .torrent at an address is read when
// the download runs, which then refuses a twin).
func (m *Manager) FindTorrent(o AddOptions) (existing Info, free, ok bool) {
	var v1, v2 string
	switch {
	case IsMagnet(o.URL):
		v1, v2 = MagnetHashes(o.URL)
	case o.Torrent == nil:
		return Info{}, false, false
	case o.TorrentFile != "":
		v1, v2 = torrentFileHashes(o.TorrentFile)
	case IsTorrentFile(o.URL) && !strings.HasPrefix(o.URL, "http"):
		v1, v2 = torrentFileHashes(o.URL)
	}
	if v1 == "" && v2 == "" {
		return Info{}, false, false
	}
	var found *Download
	for _, t := range m.twins("", v1, v2) {
		if t.key.mayRun {
			return t.d.Info(), false, true
		}
		if found == nil {
			found = t.d
		}
	}
	if found != nil {
		return found.Info(), true, true
	}
	return Info{}, false, false
}

// torrentTwin is the name of another download than id of the torrent with
// info hashes v1 and v2 that odm-libtorrent holds, running, paused or
// seeding: it would refuse the torrent a second time. "" for none.
func (m *Manager) torrentTwin(id, v1, v2 string) string {
	for _, t := range m.twins(id, v1, v2) {
		if !t.key.inSession {
			continue
		}
		t.d.mu.Lock()
		defer t.d.mu.Unlock()
		if t.d.FileName != "" {
			return t.d.FileName
		}
		return t.d.URL
	}
	return ""
}

// twin is a download of a torrent, with its key.
type twin struct {
	d   *Download
	key torrentKey
}

// twins lists the downloads other than id of the torrent with info hashes
// v1 and v2, in the list's order.
func (m *Manager) twins(id, v1, v2 string) []twin {
	m.mu.Lock()
	list := make([]*Download, 0, len(m.order))
	for _, did := range m.order {
		if d := m.downloads[did]; d != nil && did != id {
			list = append(list, d)
		}
	}
	m.mu.Unlock()
	var out []twin
	for _, d := range list {
		if k, ok := d.torrentKey(); ok && sameTorrent(v1, v2, k.v1, k.v2) {
			out = append(out, twin{d, k})
		}
	}
	return out
}

// Readdress points an unfinished download at a new address, for links that
// expire. The new address must serve the same file: the size must match,
// and once bytes are on disk the server must allow ranges so the transfer
// continues where it stopped instead of mixing two files.
func (m *Manager) Readdress(ctx context.Context, id, newURL string) error {
	d := m.get(id)
	if d == nil {
		return fmt.Errorf("download not found")
	}
	newURL = strings.TrimSpace(newURL)
	if u, err := url.Parse(newURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%q is not an http(s) address", newURL)
	}
	switch d.status() {
	case StatusDownloading, StatusQueued:
		return fmt.Errorf("pause the download before changing its address")
	case StatusComplete:
		return fmt.Errorf("the download is already complete")
	}
	d.mu.Lock()
	if d.Site != nil {
		d.mu.Unlock()
		return fmt.Errorf("a video page cannot change its address; add the new page as a new download")
	}
	if d.Torrent != nil {
		d.mu.Unlock()
		return fmt.Errorf("a torrent cannot change its address; add the new one as a new download")
	}
	headers, total, done, probed := d.Headers, d.Total, d.doneLocked(), len(d.Chunks) > 0
	stream := d.Stream != nil
	if stream && d.Stream.Video != "" && d.Stream.Variant == "" {
		// Added with a fixed media playlist: nothing identifies which
		// rendition of a new manifest would be the same one.
		d.mu.Unlock()
		return fmt.Errorf("this stream was added from a fixed playlist; add the new address as a new download")
	}
	if stream {
		// A stream re-reads its manifest on every run, and the segment
		// counts (kept) stop a different stream from being mixed in. The
		// pinned rendition is kept too, so the new manifest must offer
		// the same one.
		d.URL, d.FinalURL = newURL, ""
		d.Stream.Manifest = newURL
		d.Stream.Video, d.Stream.Audio = "", ""
		if d.Status == StatusError {
			d.Status, d.Err = StatusPaused, ""
		}
	}
	d.mu.Unlock()
	if stream {
		m.changed(d)
		return nil
	}

	if !probed { // never started: the next start probes the new address
		d.mu.Lock()
		d.URL, d.FinalURL = newURL, ""
		d.mu.Unlock()
		m.changed(d)
		return nil
	}
	p, err := inspectWith(ctx, m.HTTPClient(), newURL, headers, m.authz)
	if err != nil {
		return fmt.Errorf("checking the new address: %w", err)
	}
	if total > 0 && p.Total > 0 && p.Total != total {
		return fmt.Errorf("the new address serves %d bytes but this download is %d bytes; it is a different file", p.Total, total)
	}
	if done > 0 && !p.RangeOK {
		return fmt.Errorf("the new address does not support resuming, so the %d bytes already downloaded cannot be kept", done)
	}
	d.mu.Lock()
	d.URL, d.FinalURL, d.cookies = newURL, p.FinalURL, p.Cookies
	d.ETag, d.LastModified = p.ETag, p.LastModified
	if d.Status == StatusError {
		d.Status, d.Err = StatusPaused, ""
	}
	d.mu.Unlock()
	m.changed(d)
	return nil
}

// Add queues a new download and returns its projection.
func (m *Manager) Add(rawURL, dir string, conns int, headers map[string]string, speedLimit int64) Info {
	return m.Create(AddOptions{URL: rawURL, Dir: dir, Connections: conns, Headers: headers, SpeedLimit: speedLimit, Start: true})
}

// List returns every download, oldest first.
func (m *Manager) List() []Info {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	out := make([]Info, 0, len(ids))
	for _, id := range ids {
		if d := m.get(id); d != nil {
			out = append(out, d.Info())
		}
	}
	return out
}

// Get returns one download by id.
func (m *Manager) Get(id string) (Info, bool) {
	if d := m.get(id); d != nil {
		return d.Info(), true
	}
	return Info{}, false
}

// Pause stops a download.
func (m *Manager) Pause(id string) bool {
	d := m.get(id)
	if d == nil {
		return false
	}
	m.mu.Lock()
	running := m.running[id]
	m.mu.Unlock()
	if running {
		d.Pause()
	} else {
		d.mu.Lock()
		if d.Status == StatusQueued {
			d.Status = StatusPaused
		}
		d.mu.Unlock()
		m.changed(d)
	}
	return true
}

// Resume restarts a paused or failed download.
func (m *Manager) Resume(id string) bool {
	if d := m.get(id); d != nil {
		m.resume(d)
	}
	return true
}

func (m *Manager) resume(d *Download) {
	d.mu.Lock()
	if d.Status != StatusComplete {
		d.Status = StatusQueued
		d.Err = ""
		// Resume cancels a pause still waiting for Start to pick it up.
		d.pauseReq = false
	}
	d.mu.Unlock()
	m.pump()
}

// PauseAll pauses every active or queued download. A started queue stays
// started: resuming its files carries on with the queue.
func (m *Manager) PauseAll() {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	for _, id := range ids {
		m.Pause(id)
	}
}

// StopAll pauses every download and stops every started queue, so nothing
// carries on by itself: a file resumed later does not pick its queue back
// up, and no queue's exit or shut-down action can fire afterwards. An exit
// or shut-down already waiting for the other queues is dropped too.
func (m *Manager) StopAll() {
	m.mu.Lock()
	m.pendingEnd = ""
	m.mu.Unlock()
	m.StopQueue("*")
}

// ResumeAll restarts every paused or failed download.
func (m *Manager) ResumeAll() {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	for _, id := range ids {
		if d := m.get(id); d != nil { // removed meanwhile
			m.resume(d)
		}
	}
}

// ClearCompleted removes finished entries (their files are kept).
func (m *Manager) ClearCompleted() int {
	m.mu.Lock()
	ids := append([]string(nil), m.order...)
	m.mu.Unlock()
	n := 0
	for _, id := range ids {
		if d := m.get(id); d != nil && d.status() == StatusComplete {
			if m.Remove(id) {
				n++
			}
		}
	}
	return n
}

// Remove stops the download and drops its state.
func (m *Manager) Remove(id string) bool { return m.RemoveWithFile(id, false) }

// RemoveWithFile stops the download, deletes its state and optionally its file.
func (m *Manager) RemoveWithFile(id string, deleteFile bool) bool {
	d := m.get(id)
	if d == nil {
		return false
	}
	d.abandon()
	// Let workers (and a stream's assembly) close their files first; on
	// Windows an open file cannot be deleted and the error is ignored.
	d.waitIdle(10 * time.Second)
	d.haltSeeding(10 * time.Second)
	d.mu.Lock()
	dir, name := d.Dir, d.FileName
	f := d.file
	d.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}

	m.saveMu.Lock()
	m.mu.Lock()
	delete(m.downloads, id)
	delete(m.running, id)
	for i, v := range m.order {
		if v == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	if m.store != nil {
		_ = m.store.Delete(id)
	}
	m.saveMu.Unlock()

	if d.Torrent != nil {
		d.removeTorrent(deleteFile)
	} else if name != "" {
		_ = os.Remove(filepath.Join(dir, name+".odmpart"))
		// A stream keeps its segments in a folder as big as the video.
		_ = os.RemoveAll(filepath.Join(dir, name+".odmparts"))
		if deleteFile {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	m.fire()
	m.pump()
	return true
}

// Path returns the on-disk path of a download for open/reveal actions.
func (m *Manager) Path(id string) (string, bool) {
	d := m.get(id)
	if d == nil {
		return "", false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.FileName == "" {
		return "", false
	}
	return d.pathLocked(), true
}

func (m *Manager) get(id string) *Download {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.downloads[id]
}

func (m *Manager) pump() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx == nil {
		return
	}
	defer m.settleQueuesLocked()
	if m.limitHit {
		return // over the download limit: nothing new starts until it clears
	}
	busy := map[string]int{}
	for id := range m.running {
		if d := m.downloads[id]; d != nil {
			busy[queueOf(d)]++
		}
	}
	for _, id := range m.orderedIDsLocked() {
		if m.active >= m.settings.Concurrent {
			return
		}
		d := m.downloads[id]
		if d == nil || m.running[id] {
			continue
		}
		if d.status() != StatusQueued {
			continue
		}
		q := queueOf(d)
		if m.queueRun[q] && busy[q] >= m.parallelLocked(q) {
			continue // a started queue runs its own number of files at once
		}
		m.running[id] = true
		m.active++
		busy[q]++
		go m.run(d)
	}
}

// settleQueuesLocked retires started queues that have nothing left to do.
// Paused items keep a queue open: the user interrupted it, it did not finish.
func (m *Manager) settleQueuesLocked() {
	if len(m.queueRun) == 0 {
		return
	}
	open := map[string]bool{}
	for q, n := range m.syncing { // a sync check is still under way
		if n > 0 {
			open[q] = true
		}
	}
	for id, d := range m.downloads {
		switch d.status() {
		case StatusQueued, StatusDownloading, StatusPaused:
			open[queueOf(d)] = true
		default:
			if m.running[id] {
				open[queueOf(d)] = true
			}
		}
	}
	for q := range m.queueRun {
		if !open[q] {
			delete(m.queueRun, q)
			m.drained = append(m.drained, q)
		}
	}
}

// parallelLocked is how many files a started queue downloads at once.
func (m *Manager) parallelLocked(q string) int {
	if n := m.settings.Schedules[q].Parallel; n > 0 {
		return n
	}
	return 1
}

// orderedIDsLocked lists downloads by queue, then by their queue position.
func (m *Manager) orderedIDsLocked() []string {
	ids := append([]string(nil), m.order...)
	sort.SliceStable(ids, func(i, j int) bool {
		a, b := m.downloads[ids[i]], m.downloads[ids[j]]
		if a == nil || b == nil {
			return false
		}
		qa, qb := queueOf(a), queueOf(b)
		if qa != qb {
			return qa < qb
		}
		return a.order() < b.order()
	})
	return ids
}

func (m *Manager) run(d *Download) {
	d.Start(m.ctx)
	m.mu.Lock()
	delete(m.running, d.ID)
	if m.active > 0 {
		m.active--
	}
	m.mu.Unlock()

	if d.status() == StatusComplete {
		d.mu.Lock()
		open, dir, name := d.OpenWhenDone, d.Dir, d.FileName
		seeding := d.Torrent != nil && d.Torrent.Seeding
		d.mu.Unlock()
		if open && name != "" {
			_ = osutil.Open(filepath.Join(dir, name))
		}
		if seeding {
			go m.seed(d, false)
		}
	}
	if d.status() == StatusError && m.retryInQueue(d) {
		m.changed(d)
		m.pump()
		return
	}
	m.changed(d)
	m.pump()
	m.whenDone()
}

// retryInQueue re-queues a failed download when its queue is running and its
// schedule allows more attempts. Download.Start already retries connections
// with backoff, so this is for a file that failed outright.
func (m *Manager) retryInQueue(d *Download) bool {
	m.mu.Lock()
	q := queueOf(d)
	sc := m.settings.Schedules[q]
	ok := m.queueRun[q] && sc.RetriesEnabled && m.attempts[d.ID] < sc.Retries
	if ok {
		m.attempts[d.ID]++
	}
	m.mu.Unlock()
	if ok {
		d.mu.Lock()
		d.Status = StatusQueued
		d.Err = ""
		d.mu.Unlock()
	}
	return ok
}

// seed has a finished torrent seed, outside the queue's slots; readd puts
// it back into the session first (after ODM started).
func (m *Manager) seed(d *Download, readd bool) {
	b := Torrents
	m.mu.Lock()
	ctx := m.ctx
	m.mu.Unlock()
	if b == nil || ctx == nil {
		return
	}
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	if !d.beginSeeding(cancel, done) {
		cancel()
		return
	}
	defer func() {
		cancel()
		d.endSeeding()
		close(done)
		m.changed(d)
	}()
	d.seedTorrent(sctx, b, readd)
}

// StopSeeding ends a finished torrent's seeding; false when id is not
// seeding.
func (m *Manager) StopSeeding(id string) bool {
	d := m.get(id)
	if d == nil {
		return false
	}
	d.mu.Lock()
	cancel := d.seedCancel
	seeding := d.Torrent != nil && d.Torrent.Seeding
	switch {
	case cancel != nil:
		d.seedStop = true
	case seeding:
		d.Torrent.Seeding = false // not running: nothing else to stop
	}
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	} else if seeding {
		m.changed(d)
	}
	return cancel != nil || seeding
}

func (m *Manager) changed(d *Download) { m.updated(d, false) }

// updated saves d and tells the listeners. progress marks an update of the
// bytes done only, which a running download saves at most every syncEvery
// (Download.persist).
func (m *Manager) updated(d *Download, progress bool) {
	if m.store != nil {
		d.persist(progress, func(st State) {
			m.saveMu.Lock()
			// The run goroutine reports a download once more after Start
			// returns, which can be after RemoveWithFile deleted its state.
			// Saving it then would bring the download back at the next
			// start.
			if m.get(d.ID) == d {
				_ = m.store.Save(st)
			}
			m.saveMu.Unlock()
		})
	}
	m.fire()
}

func (m *Manager) fire() {
	if m.onChange != nil {
		m.onChange()
	}
}

func (d *Download) status() Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Status
}

// checkSchedule starts and stops each queue at its configured times.
func (m *Manager) checkSchedule(now time.Time) {
	m.mu.Lock()
	scheds := make(map[string]QueueSchedule, len(m.settings.Schedules))
	for q, sc := range m.settings.Schedules {
		scheds[q] = sc
	}
	m.mu.Unlock()
	hm, day := now.Format("15:04"), now.Format("2006-01-02")
	for q, sc := range scheds {
		if sc.StartEnabled && sc.StartAt == hm && startDay(sc, now) && m.firstToday(q+"\x00start", day) {
			m.StartQueue(q)
		}
		// Stop only touches a queue the scheduler (or Start Queue) is running,
		// or one that is repeating, so downloads started by hand in that queue
		// are left alone.
		if sc.StopEnabled && sc.StopAt == hm && (m.isRunning(q) || m.repeating(q)) && m.firstToday(q+"\x00stop", day) {
			m.StopQueue(q)
		}
		if sc.RepeatMinutes > 0 && m.repeatDue(q, sc.RepeatMinutes, now) {
			m.startQueueAt(q, now)
		}
	}
}

// repeating reports whether q is in a repeat cycle: started, not stopped.
func (m *Manager) repeating(q string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.repeatFrom[q]
	return ok
}

// repeatDue reports whether a repeating queue should start again: it is in
// a repeat cycle, is not running now (a paused file keeps it running), and
// was last started at least minutes ago.
func (m *Manager) repeatDue(q string, minutes int, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	from, ok := m.repeatFrom[q]
	if !ok || m.queueRun[q] {
		return false
	}
	return !now.Before(from.Add(time.Duration(minutes) * time.Minute))
}

// startDay reports whether the start time applies on now's date: the one
// date in "once" mode, otherwise the ticked weekdays.
func startDay(sc QueueSchedule, now time.Time) bool {
	if sc.OnceDate != "" {
		return now.Format("2006-01-02") == sc.OnceDate
	}
	return len(sc.Days) == 7 && sc.Days[int(now.Weekday())]
}

func (m *Manager) isRunning(q string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.queueRun[q]
}

// QueueRunning reports whether a queue was started and is still working.
func (m *Manager) QueueRunning(q string) bool {
	m.mu.Lock()
	q = m.settings.canonicalQueue(q)
	m.mu.Unlock()
	return m.isRunning(q)
}

// QueueRepeating reports whether a queue set to start again every so many
// minutes is in its repeat cycle (started and not stopped), running or not.
func (m *Manager) QueueRepeating(q string) bool {
	m.mu.Lock()
	q = m.settings.canonicalQueue(q)
	sc := m.settings.Schedules[q]
	m.mu.Unlock()
	return sc.RepeatMinutes > 0 && m.repeating(q)
}

// firstToday reports whether action has not run yet on day, recording it.
func (m *Manager) firstToday(action, day string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.schedFired[action] == day {
		return false
	}
	m.schedFired[action] = day
	return true
}

// whenDone runs the finish actions of queues that completed on their own.
// "Open file" runs at once; exit and shutdown wait until no queue is running
// and nothing is transferring. An idle list alone is not enough: finishing a
// single manual download, or pausing everything, must never shut down.
func (m *Manager) whenDone() {
	m.mu.Lock()
	drained := m.drained
	m.drained = nil
	var opens []Action
	for _, q := range drained {
		sc := m.settings.Schedules[q]
		if sc.RepeatMinutes > 0 {
			continue // it starts again; it has not finished
		}
		if sc.OpenWhenDone != "" {
			opens = append(opens, Action{Kind: ActionOpen, Queue: q, Path: sc.OpenWhenDone})
		}
		if a := sc.FinishAction(); finishRank(a) > finishRank(m.pendingEnd) {
			m.pendingEnd = a
		}
	}
	var end string
	if m.pendingEnd != "" && m.active == 0 && len(m.queueRun) == 0 {
		end, m.pendingEnd = m.pendingEnd, ""
	}
	handler := m.onAction
	m.mu.Unlock()
	if handler == nil {
		return
	}
	for _, a := range opens {
		handler(a)
	}
	if end != "" {
		handler(Action{Kind: end})
	}
}

// trackLimit keeps a rolling log of bytes received and, when DownloadLimits
// is on and the window total reaches the cap, pauses everything and blocks
// new transfers until enough of the window has passed.
func (m *Manager) trackLimit(now time.Time) {
	m.mu.Lock()
	lim := m.settings.Limits
	var got int64
	for id, d := range m.downloads {
		done := d.doneBytes()
		if prev, ok := m.limitLast[id]; ok && done > prev {
			got += done - prev
		}
		m.limitLast[id] = done
	}
	for id := range m.limitLast {
		if m.downloads[id] == nil {
			delete(m.limitLast, id)
		}
	}
	if got > 0 {
		m.limitWin = append(m.limitWin, limitSample{at: now, bytes: got})
	}
	cut := now.Add(-time.Duration(lim.Hours) * time.Hour)
	var total int64
	keep := m.limitWin[:0]
	for _, s := range m.limitWin {
		if s.at.After(cut) {
			keep = append(keep, s)
			total += s.bytes
		}
	}
	m.limitWin = keep
	over := lim.Enabled && total >= int64(lim.MB)<<20
	hit := over && !m.limitHit
	cleared := !over && m.limitHit
	m.limitHit = over
	handler, warn := m.onAction, !lim.NoWarning
	m.mu.Unlock()

	if hit {
		m.PauseAll()
		if handler != nil && warn {
			handler(Action{Kind: ActionLimit})
		}
	}
	if cleared {
		m.pump()
	}
}

func newID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return time.Now().Format("20060102150405")
	}
	return hex.EncodeToString(b)
}
