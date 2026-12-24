package play

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows/registry"
)

// appPath is a program's entry under App Paths, which installers write
// for "Run" and the shell to find it.
func appPath(exe string) string {
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		k, err := registry.OpenKey(root, `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\`+exe, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		v, _, err := k.GetStringValue("")
		k.Close()
		if err == nil && v != "" {
			return v
		}
	}
	return ""
}

// regValue is a string value of a key under HKLM, then HKCU.
func regValue(path, name string) string {
	for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
		k, err := registry.OpenKey(root, path, registry.QUERY_VALUE|registry.WOW64_64KEY)
		if err != nil {
			continue
		}
		v, _, err := k.GetStringValue(name)
		k.Close()
		if err == nil && v != "" {
			return v
		}
	}
	return ""
}

func programs(rel ...string) []string {
	var out []string
	for _, env := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)", "LOCALAPPDATA"} {
		base := os.Getenv(env)
		if base == "" {
			continue
		}
		for _, r := range rel {
			out = append(out, filepath.Join(base, r))
		}
	}
	return out
}

func find(id string) string {
	home, _ := os.UserHomeDir()
	switch id {
	case "mpv":
		return firstFile(append([]string{onPath("mpv.exe"), appPath("mpv.exe"),
			filepath.Join(home, "scoop", "apps", "mpv", "current", "mpv.exe")},
			programs(`mpv\mpv.exe`, `Programs\mpv\mpv.exe`)...)...)
	case "vlc":
		dir := regValue(`SOFTWARE\VideoLAN\VLC`, "InstallDir")
		paths := []string{appPath("vlc.exe"), onPath("vlc.exe")}
		if dir != "" {
			paths = append([]string{filepath.Join(dir, "vlc.exe")}, paths...)
		}
		return firstFile(append(paths, programs(`VideoLAN\VLC\vlc.exe`)...)...)
	case "mpc-hc":
		return firstFile(append([]string{regValue(`SOFTWARE\MPC-HC\MPC-HC`, "ExePath"), appPath("mpc-hc64.exe"), appPath("mpc-hc.exe")},
			programs(`MPC-HC\mpc-hc64.exe`, `MPC-HC\mpc-hc.exe`, `K-Lite Codec Pack\MPC-HC64\mpc-hc64.exe`)...)...)
	case "potplayer":
		return firstFile(append([]string{appPath("PotPlayerMini64.exe"), appPath("PotPlayerMini.exe")},
			programs(`DAUM\PotPlayer\PotPlayerMini64.exe`, `DAUM\PotPlayer\PotPlayerMini.exe`, `PotPlayer\PotPlayerMini64.exe`)...)...)
	}
	return ""
}
