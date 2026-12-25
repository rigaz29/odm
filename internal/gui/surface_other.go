//go:build gui && !windows

package gui

import (
	"errors"

	"github.com/wailsapp/wails/v3/pkg/application"
)

func seeThrough(*application.WebviewWindowOptions) {}

func newSurface(application.Window) (uintptr, error) {
	return 0, errors.New("mpv plays inside ODM's window on Windows only")
}

func fitSurface(application.Window, uintptr) {}
