package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeEncoder is the part of the fake ffmpeg (fakeFFmpegMain) that
// encodes. It has hevc_nvenc and libx265; the encoders named in
// FAKE_FFMPEG_BROKEN fail, as a graphics card's encoder does where the
// card is missing. Reading a file ("-i" last) describes a 10 s video in
// FAKE_FFMPEG_VIDEO (h264 when unset, none for no video stream) with AAC
// sound. An encode writes "hevc:" and the first half of the input, or the
// input twice with FAKE_FFMPEG_BIGGER; with FAKE_FFMPEG_SLOW it waits half
// way until it is killed. It returns for any other run.
func fakeEncoder(args []string) {
	value := func(flag string) string {
		if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	switch {
	case slices.Contains(args, "-encoders"):
		fmt.Println(" V....D hevc_nvenc           NVIDIA NVENC hevc encoder (codec hevc)")
		fmt.Println(" V....D libx265              libx265 H.265 / HEVC (codec hevc)")
		os.Exit(0)
	case len(args) >= 2 && args[len(args)-2] == "-i":
		in := args[len(args)-1]
		fmt.Fprintf(os.Stderr, "Input #0, matroska,webm, from '%s':\n  Duration: 00:00:10.00, start: 0.000000, bitrate: 3 kb/s\n", in)
		video := os.Getenv("FAKE_FFMPEG_VIDEO")
		if video == "" {
			video = "h264"
		}
		if video != "none" {
			fmt.Fprintf(os.Stderr, "  Stream #0:0: Video: %s (High), yuv420p(tv, bt709, progressive), 1920x1080, 25 fps\n", video)
		}
		fmt.Fprintln(os.Stderr, "  Stream #0:1(eng): Audio: aac (LC), 48000 Hz, stereo, fltp (default)")
		fmt.Fprintln(os.Stderr, "At least one output file must be specified")
		os.Exit(1)
	case slices.Contains(args, "-c:v"):
		enc := value("-c:v")
		if slices.Contains(strings.Split(os.Getenv("FAKE_FFMPEG_BROKEN"), ","), enc) {
			fmt.Fprintln(os.Stderr, "Cannot load the encoder's library")
			os.Exit(1)
		}
		data, err := os.ReadFile(value("-i"))
		if err != nil {
			os.Exit(1)
		}
		fmt.Println("out_time_us=5000000\nprogress=continue")
		if os.Getenv("FAKE_FFMPEG_SLOW") != "" {
			time.Sleep(time.Minute)
		}
		out := append([]byte("hevc:"), data[:len(data)/2]...)
		if os.Getenv("FAKE_FFMPEG_BIGGER") != "" {
			out = append(data, data...)
		}
		if err := os.WriteFile(args[len(args)-1], out, 0o644); err != nil {
			os.Exit(1)
		}
		fmt.Println("out_time_us=10000000\nprogress=end")
		os.Exit(0)
	}
}

// convertFixture serves body as a file and returns a started manager
// whose ffmpeg is the fake one.
func convertFixture(t *testing.T, body []byte) (*Manager, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ODM_TOOLS_DIR", t.TempDir()) // no ffmpeg-enc of this PC's
	failedEncoders.Range(func(k, _ any) bool { failedEncoders.Delete(k); return true })
	m := NewManager(Settings{Dir: t.TempDir()}, "")
	fakeFFmpeg(t, "copy") // after NewManager, which sets the Settings' path
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Begin(ctx)
	return m, srv.URL + "/clip.mkv"
}

func waitDone(t *testing.T, m *Manager, id string) Info {
	t.Helper()
	waitFor(t, "the download to finish", func() bool {
		i, _ := m.Get(id)
		return i.Status == StatusComplete || i.Status == StatusError
	})
	i, _ := m.Get(id)
	return i
}

// leftovers lists dir's files other than want.
func leftovers(t *testing.T, dir string, want ...string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if !slices.Contains(want, e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out
}

var clip = []byte(strings.Repeat("h264 video and aac sound ", 160))

func TestConvertFinishedVideo(t *testing.T) {
	// The graphics card's encoder is built in but fails: x265 does it.
	t.Setenv("FAKE_FFMPEG_BROKEN", "hevc_nvenc")
	m, url := convertFixture(t, clip)
	dir := t.TempDir()
	info := m.Create(AddOptions{URL: url, Dir: dir, Start: true, Convert: ConvertHEVC})
	got := waitDone(t, m, info.ID)
	if got.Status != StatusComplete || got.FileName != "clip.mp4" {
		t.Fatalf("status %s (%q), name %q", got.Status, got.Error, got.FileName)
	}
	data, err := os.ReadFile(filepath.Join(dir, "clip.mp4"))
	if err != nil || !strings.HasPrefix(string(data), "hevc:") {
		t.Fatalf("converted file: %.20q %v", data, err)
	}
	if got.ConvertEncoder != "libx265" || got.ConvertedFrom != int64(len(clip)) || got.ConvertedTo != int64(len(data)) || got.ConvertNote != "" {
		t.Fatalf("encoder %q, sizes %d → %d, note %q", got.ConvertEncoder, got.ConvertedFrom, got.ConvertedTo, got.ConvertNote)
	}
	if extra := leftovers(t, dir, "clip.mp4"); len(extra) > 0 {
		t.Fatalf("left in the folder: %v", extra)
	}
	// The result survives a restart.
	states, _ := m.Export()
	if !strings.Contains(string(states), `"converted_to"`) || !strings.Contains(string(states), `"convert": "hevc"`) {
		t.Fatalf("not saved: %s", states)
	}
}

func TestConvertKeepsTheOriginal(t *testing.T) {
	cases := []struct {
		name, env, val, note string
	}{
		{"no smaller", "FAKE_FFMPEG_BIGGER", "1", NoteNotSmaller},
		{"vp9", "FAKE_FFMPEG_VIDEO", "vp9", NoteCompact},
		{"no video", "FAKE_FFMPEG_VIDEO", "none", NoteNoVideo},
		{"every encoder fails", "FAKE_FFMPEG_BROKEN", "hevc_nvenc,libx265", NoteFailedEnc},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(c.env, c.val)
			m, url := convertFixture(t, clip)
			dir := t.TempDir()
			info := m.Create(AddOptions{URL: url, Dir: dir, Start: true, Convert: ConvertHEVC})
			got := waitDone(t, m, info.ID)
			if got.Status != StatusComplete || got.FileName != "clip.mkv" || got.ConvertNote != c.note {
				t.Fatalf("status %s (%q), name %q, note %q", got.Status, got.Error, got.FileName, got.ConvertNote)
			}
			data, err := os.ReadFile(filepath.Join(dir, "clip.mkv"))
			if err != nil || string(data) != string(clip) {
				t.Fatalf("the original: %v", err)
			}
			if extra := leftovers(t, dir, "clip.mkv"); len(extra) > 0 {
				t.Fatalf("left in the folder: %v", extra)
			}
		})
	}
}

func TestConvertCopiesH265IntoMP4(t *testing.T) {
	t.Setenv("FAKE_FFMPEG_VIDEO", "hevc")
	m, url := convertFixture(t, clip)
	dir := t.TempDir()
	info := m.Create(AddOptions{URL: url, Dir: dir, Start: true, Convert: ConvertHEVC})
	got := waitDone(t, m, info.ID)
	data, _ := os.ReadFile(filepath.Join(dir, "clip.mp4"))
	if got.FileName != "clip.mp4" || got.ConvertEncoder != "copy" || !strings.HasPrefix(string(data), "remuxed:") {
		t.Fatalf("name %q, encoder %q, file %.20q", got.FileName, got.ConvertEncoder, data)
	}
}

func TestConvertWithoutAnEncoder(t *testing.T) {
	m, url := convertFixture(t, clip)
	setFFmpegPath(filepath.Join(t.TempDir(), "missing.exe"))
	dir := t.TempDir()
	info := m.Create(AddOptions{URL: url, Dir: dir, Start: true, Convert: ConvertHEVC})
	got := waitDone(t, m, info.ID)
	if got.Status != StatusComplete || got.FileName != "clip.mkv" || got.ConvertNote != NoteNoEncoder {
		t.Fatalf("status %s, name %q, note %q", got.Status, got.FileName, got.ConvertNote)
	}
}

func TestPauseWhileConvertingKeepsTheOriginal(t *testing.T) {
	t.Setenv("FAKE_FFMPEG_SLOW", "1")
	m, url := convertFixture(t, clip)
	dir := t.TempDir()
	info := m.Create(AddOptions{URL: url, Dir: dir, Start: true, Convert: ConvertHEVC})
	waitFor(t, "the conversion to run", func() bool {
		i, _ := m.Get(info.ID)
		return i.Converting == convertRunning && i.ConvertProgress > 0
	})
	m.Pause(info.ID)
	got := waitDone(t, m, info.ID)
	if got.Status != StatusComplete || got.FileName != "clip.mkv" || got.ConvertNote != NoteStopped || got.Converting != "" {
		t.Fatalf("status %s (%q), name %q, note %q, converting %q", got.Status, got.Error, got.FileName, got.ConvertNote, got.Converting)
	}
	waitFor(t, "the half file to go", func() bool { return len(leftovers(t, dir, "clip.mkv")) == 0 })
}

func TestRemoveWhileConverting(t *testing.T) {
	t.Setenv("FAKE_FFMPEG_SLOW", "1")
	m, url := convertFixture(t, clip)
	dir := t.TempDir()
	info := m.Create(AddOptions{URL: url, Dir: dir, Start: true, Convert: ConvertHEVC})
	waitFor(t, "the conversion to run", func() bool {
		i, _ := m.Get(info.ID)
		return i.Converting == convertRunning
	})
	if !m.RemoveWithFile(info.ID, true) {
		t.Fatal("not removed")
	}
	waitFor(t, "the files to go", func() bool { return len(leftovers(t, dir)) == 0 })
}

func TestOneConversionAtATime(t *testing.T) {
	t.Setenv("FAKE_FFMPEG_SLOW", "1")
	m, url := convertFixture(t, clip)
	dir := t.TempDir()
	a := m.Create(AddOptions{URL: url, Dir: dir, FileName: "a.mkv", Start: true, Convert: ConvertHEVC})
	b := m.Create(AddOptions{URL: url, Dir: dir, FileName: "b.mkv", Start: true, Convert: ConvertHEVC})
	waitFor(t, "one to convert and one to wait", func() bool {
		ia, _ := m.Get(a.ID)
		ib, _ := m.Get(b.ID)
		states := []string{ia.Converting, ib.Converting}
		return slices.Contains(states, convertRunning) && slices.Contains(states, convertWaiting)
	})
	m.Pause(a.ID)
	m.Pause(b.ID)
	waitDone(t, m, a.ID)
	waitDone(t, m, b.ID)
}

func TestConvertIgnoredForATorrent(t *testing.T) {
	m := NewManager(Settings{Dir: t.TempDir()}, "")
	info := m.Create(AddOptions{URL: "magnet:?xt=urn:btih:" + strings.Repeat("a", 40), Convert: ConvertHEVC})
	if info.Convert != "" {
		t.Fatalf("a torrent converts: %q", info.Convert)
	}
}
