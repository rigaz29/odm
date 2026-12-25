//go:build gui

package gui

import (
	"errors"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"golang.org/x/sys/windows"
)

// The surface is the child window mpv draws in, under the web view of the
// player window, whose page is see-through where the video shows.
//
// It works only with these two, found by trying:
//   - the player window without WS_EX_NOREDIRECTIONBITMAP, which Wails
//     gives a transparent window: with it nothing of the child shows;
//   - the child without WS_CLIPSIBLINGS: with it Windows cuts away all
//     the web view covers, which is everything.

const (
	wsExControlParent = 0x00010000
	wsExAppWindow     = 0x00040000
	wsExTopmost       = 0x00000008

	wsChild     = 0x40000000
	wsVisible   = 0x10000000
	ssBlackRect = 0x00000004

	hwndBottom     = 1
	swpNoActivate  = 0x0010
	swpAsyncWindow = 0x4000
)

var (
	createWindowEx  = user32.NewProc("CreateWindowExW")
	setWindowPos    = user32.NewProc("SetWindowPos")
	getClientRect   = user32.NewProc("GetClientRect")
	errNoPlayWindow = errors.New("the player window is not open")
)

// seeThrough makes o a window a surface can show in.
func seeThrough(o *application.WebviewWindowOptions) {
	o.BackgroundType = application.BackgroundTypeTransparent
	o.Windows.ExStyle = wsExControlParent | wsExAppWindow
	if o.AlwaysOnTop {
		o.Windows.ExStyle |= wsExTopmost
	}
}

// newSurface makes the child window in win, as large as it.
func newSurface(win application.Window) (uintptr, error) {
	parent := uintptr(win.NativeWindow())
	if parent == 0 {
		return 0, errNoPlayWindow
	}
	class, err := windows.UTF16PtrFromString("Static")
	if err != nil {
		return 0, err
	}
	var host uintptr
	application.InvokeSync(func() {
		host, _, err = createWindowEx.Call(0, uintptr(unsafe.Pointer(class)), 0, wsChild|wsVisible|ssBlackRect, 0, 0, 16, 16, parent, 0, 0, 0)
	})
	if host == 0 {
		return 0, err
	}
	fitSurface(win, host)
	return host, nil
}

// fitSurface makes host as large as win's page, below it.
func fitSurface(win application.Window, host uintptr) {
	var r struct{ left, top, right, bottom int32 }
	if ok, _, _ := getClientRect.Call(uintptr(win.NativeWindow()), uintptr(unsafe.Pointer(&r))); ok == 0 {
		return
	}
	setWindowPos.Call(host, hwndBottom, 0, 0, uintptr(r.right), uintptr(r.bottom), swpNoActivate|swpAsyncWindow)
}
