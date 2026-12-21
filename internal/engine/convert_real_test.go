package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"odm/internal/ffmpeg"
	"odm/internal/media"
)

// TestConvertWithARealEncoder downloads a real video, as a file and as an
// HLS stream, and converts it with a real ffmpeg that encodes H.265:
// ODM_TEST_FFMPEG_ENC is that ffmpeg, ODM_TEST_VIDEO an H.264 video in
// MPEG-TS (a few seconds of an HLS recording). Without both it is skipped.
func TestConvertWithARealEncoder(t *testing.T) {
	bin, video := os.Getenv("ODM_TEST_FFMPEG_ENC"), os.Getenv("ODM_TEST_VIDEO")
	if bin == "" || video == "" {
		t.Skip("ODM_TEST_FFMPEG_ENC and ODM_TEST_VIDEO are not set")
	}
	src, err := os.Stat(video)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/clip.ts", func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, video) })
	mux.HandleFunc("/media.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:60\n#EXTINF:50,\nclip.ts\n#EXT-X-ENDLIST\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	t.Setenv("ODM_TOOLS_DIR", t.TempDir())
	failedEncoders.Range(func(k, _ any) bool { failedEncoders.Delete(k); return true })
	m := NewManager(Settings{Dir: t.TempDir()}, "")
	setFFmpegPath(bin)
	t.Cleanup(func() { setFFmpegPath("") })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Begin(ctx)

	for _, c := range []struct {
		name string
		opts AddOptions
	}{
		{"file", AddOptions{URL: srv.URL + "/clip.ts"}},
		{"stream", AddOptions{URL: srv.URL + "/media.m3u8", FileName: "clip.ts",
			Stream: &StreamJob{Kind: media.KindHLS, Manifest: srv.URL + "/media.m3u8"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			c.opts.Dir, c.opts.Start, c.opts.Convert = dir, true, ConvertHEVC
			start := time.Now()
			info := m.Create(c.opts)
			var got Info
			deadline := time.Now().Add(10 * time.Minute)
			for {
				got, _ = m.Get(info.ID)
				if got.Status == StatusComplete || got.Status == StatusError || time.Now().After(deadline) {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			t.Logf("%s: %s with %s in %v: %d → %d bytes, note %q %s", got.FileName, got.Status, got.ConvertEncoder,
				time.Since(start).Round(time.Millisecond), got.ConvertedFrom, got.ConvertedTo, got.ConvertNote, got.ConvertError)
			if got.Status != StatusComplete || got.FileName != "clip.mp4" || got.ConvertNote != "" {
				t.Fatalf("status %s (%q), name %q, note %q %s", got.Status, got.Error, got.FileName, got.ConvertNote, got.ConvertError)
			}
			if got.ConvertedTo <= 0 || got.ConvertedTo >= src.Size() {
				t.Fatalf("sizes %d → %d", got.ConvertedFrom, got.ConvertedTo)
			}
			out, err := ffmpeg.Probe(context.Background(), bin, filepath.Join(dir, "clip.mp4"))
			if err != nil || out.Video != "hevc" || len(out.Audio) != 1 || out.Duration < 49*time.Second {
				t.Fatalf("the result: %+v %v", out, err)
			}
			if extra := leftovers(t, dir, "clip.mp4"); len(extra) > 0 {
				t.Fatalf("left in the folder: %v", extra)
			}
		})
	}
}
