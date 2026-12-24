//go:build !windows

package play

func find(id string) string {
	switch id {
	case "mpv":
		return firstFile(onPath("mpv"), "/opt/homebrew/bin/mpv", "/usr/local/bin/mpv", "/Applications/mpv.app/Contents/MacOS/mpv")
	case "vlc":
		return firstFile(onPath("vlc"), "/Applications/VLC.app/Contents/MacOS/VLC")
	case "iina":
		return firstFile(onPath("iina"), "/Applications/IINA.app/Contents/MacOS/iina-cli")
	case "celluloid":
		return firstFile(onPath("celluloid"))
	}
	return ""
}
