//go:build !windows

package mpv

import (
	"errors"
	"io"
	"os/exec"
)

var errWindowsOnly = errors.New("mpv plays inside ODM's window on Windows only")

func pipeName() (string, error)               { return "", errWindowsOnly }
func dial(string) (io.ReadWriteCloser, error) { return nil, errWindowsOnly }
func hide(*exec.Cmd)                          {}
