package ffmpeg

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// probeOut is what ffmpeg 8.1 printed for a 1080p HLS recording.
const probeOut = `Input #0, mpegts, from 'bbb.ts':
  Duration: 00:00:50.02, start: 10.010100, bitrate: 7252 kb/s
  Program 1
    Metadata:
      service_name    : lumberjack
  Stream #0:0[0x101]: Audio: aac (LC) ([15][0][0][0] / 0x000F), 44100 Hz, stereo, fltp, 153 kb/s, start 10.010100
  Stream #0:1[0x102]: Video: h264 (High) ([27][0][0][0] / 0x001B), yuv420p(progressive), 1920x1080 [SAR 1:1 DAR 16:9], 60 fps, 60 tbr, 90k tbn, start 10.033322
At least one output file must be specified
`

func TestParseProbe(t *testing.T) {
	m, ok := parseProbe(probeOut)
	if !ok || m.Video != "h264" || m.PixFmt != "yuv420p" || m.TenBit() || !slices.Equal(m.Audio, []string{"aac"}) {
		t.Fatalf("%+v", m)
	}
	if m.Duration != 50*time.Second+20*time.Millisecond {
		t.Fatalf("duration %v", m.Duration)
	}
	if !m.CopiesAudio() {
		t.Fatal("AAC is copied into MP4")
	}

	tenBit := `Input #0, matroska,webm, from 'x.mkv':
  Duration: 01:02:03.50, start: 0.000000, bitrate: 900 kb/s
  Stream #0:0(eng): Video: hevc (Main 10), yuv420p10le(tv, bt2020nc/bt2020/smpte2084), 3840x2160, SAR 1:1 DAR 16:9, 23.98 fps (default)
  Stream #0:1(eng): Audio: opus, 48000 Hz, stereo, fltp (default)
  Stream #0:2(eng): Audio: eac3, 48000 Hz, 5.1(side), fltp, 640 kb/s
  Stream #0:3: Video: mjpeg (Baseline), yuvj420p(pc, bt470bg/unknown/unknown), 600x600, 90k tbr (attached pic)
`
	m, ok = parseProbe(tenBit)
	if !ok || m.Video != "hevc" || !m.TenBit() || m.Duration != time.Hour+2*time.Minute+3500*time.Millisecond {
		t.Fatalf("%+v", m)
	}
	if !slices.Equal(m.Audio, []string{"opus", "eac3"}) || m.CopiesAudio() {
		t.Fatalf("audio %v: Opus becomes AAC", m.Audio)
	}

	// A cover picture is not a video; a file ffmpeg cannot read is no file.
	m, ok = parseProbe("Input #0, mp3, from 'a.mp3':\n  Duration: N/A\n  Stream #0:0: Audio: mp3, 44100 Hz\n  Stream #0:1: Video: png, rgb24(pc), 500x500 (attached pic)\n")
	if !ok || m.Video != "" || m.Duration != 0 {
		t.Fatalf("%+v", m)
	}
	if _, ok := parseProbe("a.bin: Invalid data found when processing input"); ok {
		t.Fatal("read a file ffmpeg could not")
	}
}

func TestParseEncoders(t *testing.T) {
	out := `Encoders:
 V..... = Video
 ------
 V....D libx265              libx265 H.265 / HEVC (codec hevc)
 V....D hevc_amf             AMD AMF HEVC encoder (codec hevc)
 V....D hevc_nvenc           NVIDIA NVENC hevc encoder (codec hevc)
 V..... hevc_qsv             HEVC (Intel Quick Sync Video acceleration) (codec hevc)
 A....D aac                  AAC (Advanced Audio Coding)
`
	// The graphics cards' first, x265 last, whatever ffmpeg's order.
	if got := parseEncoders([]byte(out)); !slices.Equal(got, []string{"hevc_nvenc", "hevc_amf", "hevc_qsv", "libx265"}) {
		t.Fatalf("%v", got)
	}
	if got := parseEncoders([]byte(" A....D aac  AAC\n")); len(got) != 0 {
		t.Fatalf("an ffmpeg without H.265: %v", got)
	}
}

func TestEncodeArgs(t *testing.T) {
	args := strings.Join(encodeArgs("in.ts", "out.odmconv", EncodeOptions{Encoder: "libx265", CopyAudio: true}), " ")
	for _, want := range []string{"-i in.ts", "-map 0:v:0 -map 0:a? -sn -dn", "-c:v libx265", "-crf 26", "-pix_fmt yuv420p ", "-tag:v hvc1",
		"-c:a copy", "-movflags +faststart", "-progress pipe:1", "-f mp4 out.odmconv"} {
		if !strings.Contains(args, want) {
			t.Fatalf("%q lacks %q", args, want)
		}
	}
	args = strings.Join(encodeArgs("in", "out", EncodeOptions{Encoder: "hevc_amf", Quality: QualitySmall, TenBit: true}), " ")
	for _, want := range []string{"-c:v hevc_amf", "-qp_i 31", "-pix_fmt p010le", "-profile:v main10", "-c:a aac"} {
		if !strings.Contains(args, want) {
			t.Fatalf("%q lacks %q", args, want)
		}
	}
	if args := strings.Join(videoArgs(EncodeOptions{Encoder: "libx265", Quality: QualityHigh, TenBit: true}), " "); !strings.Contains(args, "-crf 22") || !strings.Contains(args, "yuv420p10le") {
		t.Fatal(args)
	}
}

func TestReadProgress(t *testing.T) {
	var got []float64
	in := "frame=10\nout_time_us=2500000\nprogress=continue\nout_time_us=N/A\nout_time_ms=5000000\nout_time_us=12000000\nprogress=end\n"
	readProgress(strings.NewReader(in), 10*time.Second, func(p float64) { got = append(got, p) })
	if !slices.Equal(got, []float64{0.25, 0.5, 1}) {
		t.Fatalf("%v", got)
	}
	// Without a length nothing is reported, and the output is still read.
	readProgress(strings.NewReader(in), 0, func(p float64) { t.Fatal("reported") })
}
