package play

import (
	"os"
	"syscall"
)

func init() {
	// Go opens a file without FILE_SHARE_DELETE, so a torrent's file being
	// read could not be renamed into place when it finishes.
	openShared = func(path string) (*os.File, error) {
		p, err := syscall.UTF16PtrFromString(path)
		if err != nil {
			return nil, err
		}
		h, err := syscall.CreateFile(p, syscall.GENERIC_READ,
			syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
			nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
		return os.NewFile(uintptr(h), path), nil
	}
}
