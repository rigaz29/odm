//go:build gui

package gui

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// appWindows opens ODM's other windows: New Download for a download the
// browser handed over, a progress window per download, the download
// complete window. Each loads the same page, which shows the view its
// address names (?view=…). They keep Windows' own frame and title bar:
// only the main window draws its own.
type appWindows struct {
	app        *application.App
	background application.RGBA
	theme      application.Theme
	// playerClosed is told that the player window of a token closes.
	playerClosed func(token string)

	mu       sync.Mutex
	surfaces map[string]uintptr // what mpv draws in, by the window's name
}

func (w *appWindows) open(name, title, view string, query url.Values, width, height int, onTop bool, more ...func(*application.WebviewWindowOptions)) application.Window {
	if win, ok := w.app.Window.GetByName(name); ok {
		win.Show()
		win.Focus()
		return win
	}
	query.Set("view", view)
	// Smaller on a screen too small for it, with room for Windows' frame
	// (workarea.go).
	areaW, areaH, _ := workArea()
	width, height = fitSize(width, height, areaW, areaH, 64)
	o := application.WebviewWindowOptions{
		Name:             name,
		Title:            title,
		Width:            width,
		Height:           height,
		MinWidth:         min(width, 420),
		MinHeight:        min(height, 240),
		URL:              "/?" + query.Encode(),
		BackgroundColour: w.background,
		AlwaysOnTop:      onTop,
		InitialPosition:  application.WindowCentered,
		Windows:          application.WindowsWindow{Theme: w.theme},
	}
	for _, f := range more {
		f(&o)
	}
	win := w.app.Window.NewWithOptions(o)
	win.Focus()
	return win
}

// openAdd shows the New Download window for the hand-off token. It stays
// above other windows: the browser keeps the focus (Windows does not let
// a background program take it), and the window would open behind it.
func (w *appWindows) openAdd(token string) {
	w.open("add-"+token, "New Download", "add", url.Values{"token": {token}}, 640, 600, true)
}

// openPlayer shows a player window. It opens above the other windows, as
// the New Download window does, since the browser keeps the focus; the
// window's pin lets it go behind them (playerOnTop).
func (w *appWindows) openPlayer(token string) {
	name := "play-" + token
	win := w.open(name, "ODM Player", "player", url.Values{"token": {token}}, 960, 580, true, seeThrough)
	win.OnWindowEvent(events.Common.WindowDidResize, func(*application.WindowEvent) {
		w.mu.Lock()
		host := w.surfaces[name]
		w.mu.Unlock()
		if host != 0 {
			fitSurface(win, host)
		}
	})
	win.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) {
		w.mu.Lock()
		delete(w.surfaces, name)
		w.mu.Unlock()
		if w.playerClosed != nil {
			go w.playerClosed(token)
		}
	})
}

// playerSurface is the window mpv draws in, inside the player window of
// token (surface_windows.go), made the first time.
func (w *appWindows) playerSurface(token string) (uintptr, error) {
	name := "play-" + token
	win, ok := w.app.Window.GetByName(name)
	if !ok {
		return 0, errors.New("the player window is not open")
	}
	w.mu.Lock()
	host := w.surfaces[name]
	w.mu.Unlock()
	if host != 0 {
		return host, nil
	}
	host, err := newSurface(win)
	if err != nil {
		return 0, err
	}
	w.mu.Lock()
	if w.surfaces == nil {
		w.surfaces = map[string]uintptr{}
	}
	w.surfaces[name] = host
	w.mu.Unlock()
	return host, nil
}

func (w *appWindows) playerOnTop(token string, on bool) {
	if win, ok := w.app.Window.GetByName("play-" + token); ok {
		win.SetAlwaysOnTop(on)
	}
}

func (w *appWindows) openProgress(id string, torrent bool) {
	height := 620
	if torrent {
		height = 720 // the files of a torrent need the room
	}
	w.open("progress-"+id, "Download", "progress", url.Values{"id": {id}}, 580, height, false)
}

func (w *appWindows) closeProgress(id string) {
	if win, ok := w.app.Window.GetByName("progress-" + id); ok {
		win.Close()
	}
}

func (w *appWindows) openComplete(id string) {
	w.open("complete-"+id, "Download complete", "complete", url.Values{"id": {id}}, 540, 330, true)
}

// openOptions opens the Options window, or brings it forward, on tab.
func (w *appWindows) openOptions(tab string) {
	w.open("options", "ODM Options", "options", url.Values{"tab": {tab}}, 820, 640, false)
}

// openScheduler opens the Scheduler, asking for a new queue's name first
// with newQueue.
func (w *appWindows) openScheduler(newQueue bool) {
	q := url.Values{}
	if newQueue {
		q.Set("new", "1")
	}
	w.open("scheduler", "Scheduler", "scheduler", q, 860, 640, false)
}

// openNotice shows a scheduler notice above other windows: ODM may be
// out of sight when a queue finishes.
func (w *appWindows) openNotice(q url.Values) {
	w.open("notice-"+q.Get("kind"), "ODM", "notice", q, 480, 240, true)
}

// openSetup opens the Setup window, or brings it forward.
func (w *appWindows) openSetup() {
	w.open("setup", "ODM Setup", "setup", url.Values{}, 640, 740, false)
}

// pickOpen asks for a file to read, of the type pattern names.
func (w *appWindows) pickOpen(filterName, pattern string) string {
	file, err := w.app.Dialog.OpenFile().CanChooseFiles(true).AddFilter(filterName, pattern).PromptForSingleSelection()
	if err != nil {
		return ""
	}
	return file
}

// pickSave asks where to save a file, offering name.
func (w *appWindows) pickSave(name string) string {
	file, err := w.app.Dialog.SaveFile().SetFilename(name).PromptForSingleSelection()
	if err != nil {
		return ""
	}
	return file
}

// pickFolder asks for a folder with Windows' own dialog, starting in
// current. The dialog wants backslashes, and reports a folder that is not
// there as an error of its own, so such a start is left out.
func (w *appWindows) pickFolder(current string) string {
	d := w.app.Dialog.OpenFile().CanChooseDirectories(true).CanChooseFiles(false)
	if current = strings.TrimSpace(current); current != "" {
		current = filepath.Clean(filepath.FromSlash(current))
		if fi, err := os.Stat(current); err == nil && fi.IsDir() {
			d.SetDirectory(current)
		}
	}
	dir, err := d.PromptForSingleSelection()
	if err != nil {
		return ""
	}
	return dir
}

// pickFile asks for a program, starting in the folder of current.
func (w *appWindows) pickFile(current string) string {
	d := w.app.Dialog.OpenFile().CanChooseFiles(true).CanChooseDirectories(false)
	if current = strings.TrimSpace(current); current != "" {
		dir := filepath.Dir(filepath.Clean(filepath.FromSlash(current)))
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			d.SetDirectory(dir)
		}
	}
	file, err := d.PromptForSingleSelection()
	if err != nil {
		return ""
	}
	return file
}
