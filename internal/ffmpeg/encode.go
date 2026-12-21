package ffmpeg

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"odm/internal/tools"
)

// Converting a finished video to H.265 in MP4 is the one place ODM
// re-encodes. The ffmpeg that only copies (ffmpeg-min) has no encoder, so
// LocateEncoder looks for one that has: the person's own, or ffmpeg-enc
// (scripts/ffmpeg-enc.sh), which ODM downloads on Windows.

// HEVCEncoders are the H.265 encoders ODM uses, in the order it tries
// them: a graphics card's own (fast, the work off the processor), then
// x265 on the processor. An encoder that is built in does not mean its
// hardware is there: one that fails here is passed over (see Encode).
var HEVCEncoders = []string{"hevc_nvenc", "hevc_amf", "hevc_qsv", "hevc_videotoolbox", "libx265"}

// Qualities of a conversion: what Settings.ConvertQuality holds.
const (
	QualityHigh     = "high"
	QualityBalanced = "balanced" // the default, which "" reads as
	QualitySmall    = "small"
)

// EncoderName is ffmpeg-enc's program in ODM's tools folder.
func EncoderName() string {
	if runtime.GOOS == "windows" {
		return "ffmpeg-enc.exe"
	}
	return "ffmpeg-enc"
}

// encoderCache keeps each program's H.265 encoders by path and the time
// the file changed: asking ffmpeg takes a moment, and the answer only
// changes with the program.
var encoderCache sync.Map // string -> cachedEncoders

type cachedEncoders struct {
	mod  time.Time
	list []string
}

// Encoders lists the H.265 encoders bin has, in HEVCEncoders' order.
func Encoders(ctx context.Context, bin string) ([]string, error) {
	st, err := os.Stat(bin)
	if err != nil {
		return nil, err
	}
	if c, ok := encoderCache.Load(bin); ok && c.(cachedEncoders).mod.Equal(st.ModTime()) {
		return c.(cachedEncoders).list, nil
	}
	cmd := exec.CommandContext(ctx, bin, "-hide_banner", "-encoders")
	hide(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	list := parseEncoders(out)
	encoderCache.Store(bin, cachedEncoders{mod: st.ModTime(), list: list})
	return list, nil
}

// parseEncoders reads "ffmpeg -encoders": after the legend, one encoder a
// line, " V....D libx265   libx265 H.265 / HEVC (codec hevc)".
func parseEncoders(out []byte) []string {
	have := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && strings.HasPrefix(f[0], "V") {
			have[f[1]] = true
		}
	}
	var list []string
	for _, e := range HEVCEncoders {
		if have[e] {
			list = append(list, e)
		}
	}
	return list
}

// LocateEncoder returns an ffmpeg with an H.265 encoder and its encoders:
// the configured one (Settings.FFmpegPath), else ffmpeg-enc in ODM's
// tools folder, else the ffmpeg Locate finds. ErrNoEncoder when none has.
func LocateEncoder(ctx context.Context, configured string) (string, []string, error) {
	var bins []string
	if strings.TrimSpace(configured) != "" {
		if b, err := Locate(configured); err == nil {
			bins = append(bins, b)
		}
	}
	if p := tools.Find(EncoderName()); p != "" {
		bins = append(bins, p)
	}
	if strings.TrimSpace(configured) == "" {
		if b, err := Locate(""); err == nil {
			bins = append(bins, b)
		}
	}
	for _, b := range bins {
		if list, err := Encoders(ctx, b); err == nil && len(list) > 0 {
			return b, list, nil
		}
	}
	return "", nil, ErrNoEncoder
}

// ErrNoEncoder means no ffmpeg at hand can encode H.265.
var ErrNoEncoder = errors.New("no ffmpeg that encodes H.265 was found")

// Media is what ffmpeg reads of a file.
type Media struct {
	Duration time.Duration // 0 when the file does not say
	Video    string        // the first video stream's codec ("h264"), "" for none
	PixFmt   string        // its pixel format ("yuv420p10le")
	Audio    []string      // the audio streams' codecs
}

// TenBit reports whether the video has more than 8 bits a sample.
func (m Media) TenBit() bool {
	return strings.Contains(m.PixFmt, "10") || strings.Contains(m.PixFmt, "12")
}

// Probe reads in's streams from what "ffmpeg -i" prints. ffmpeg then
// exits with an error, as it was given no output: that is not a failure
// as long as it read the input.
func Probe(ctx context.Context, bin, in string) (Media, error) {
	cmd := exec.CommandContext(ctx, bin, "-hide_banner", "-nostdin", "-i", in)
	hide(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = cmd.Run()
	if ctx.Err() != nil {
		return Media{}, ctx.Err()
	}
	m, ok := parseProbe(stderr.String())
	if !ok {
		return Media{}, fmt.Errorf("ffmpeg cannot read the file: %s", lastLine(stderr.String()))
	}
	return m, nil
}

var durationRe = regexp.MustCompile(`Duration: (\d+):(\d\d):(\d\d(?:\.\d+)?)`)

func parseProbe(s string) (Media, bool) {
	if !strings.Contains(s, "Input #0") {
		return Media{}, false
	}
	var m Media
	if d := durationRe.FindStringSubmatch(s); d != nil {
		h, _ := strconv.Atoi(d[1])
		mi, _ := strconv.Atoi(d[2])
		sec, _ := strconv.ParseFloat(d[3], 64)
		m.Duration = time.Duration((float64(h*3600+mi*60) + sec) * float64(time.Second))
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Stream #0:") {
			continue
		}
		if i := strings.Index(line, ": Video: "); i >= 0 {
			if m.Video != "" {
				continue
			}
			parts := topLevel(line[i+len(": Video: "):])
			m.Video = firstWord(parts[0])
			if len(parts) > 1 {
				m.PixFmt = firstWord(strings.SplitN(parts[1], "(", 2)[0])
			}
			if strings.Contains(line, "(attached pic)") {
				m.Video, m.PixFmt = "", "" // a cover picture, not a video
			}
		} else if i := strings.Index(line, ": Audio: "); i >= 0 {
			m.Audio = append(m.Audio, firstWord(line[i+len(": Audio: "):]))
		}
	}
	return m, true
}

// topLevel splits s at the commas outside parentheses:
// "h264 (High) (avc1 / 0x31637661), yuv420p(tv, bt709), 1920x1080".
func topLevel(s string) []string {
	var parts []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	return append(parts, strings.TrimSpace(s[start:]))
}

// firstWord is s up to its first space, comma or parenthesis: "opus" of
// "opus, 48000 Hz".
func firstWord(s string) string {
	f := strings.FieldsFunc(s, func(r rune) bool { return r == ' ' || r == ',' || r == '(' })
	if len(f) > 0 {
		return f[0]
	}
	return ""
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// mp4Audio are the audio codecs MP4 carries and players read: copied as
// they are. Others (Opus, Vorbis, FLAC, PCM) become AAC.
var mp4Audio = map[string]bool{"aac": true, "mp3": true, "ac3": true, "eac3": true, "alac": true}

// CopiesAudio reports whether every audio stream of m goes into MP4 as
// it is.
func (m Media) CopiesAudio() bool {
	for _, a := range m.Audio {
		if !mp4Audio[a] {
			return false
		}
	}
	return true
}

// EncodeOptions says how Encode converts.
type EncodeOptions struct {
	Encoder string // one of HEVCEncoders
	Quality string // QualityHigh, QualityBalanced or QualitySmall
	TenBit  bool   // keep 10 bits a sample (main10)
	// CopyAudio copies the audio as it is; otherwise it becomes AAC.
	CopyAudio bool
}

// level picks the value for o's quality from high, balanced and small.
func (o EncodeOptions) level(high, balanced, small int) string {
	switch o.Quality {
	case QualityHigh:
		return strconv.Itoa(high)
	case QualitySmall:
		return strconv.Itoa(small)
	}
	return strconv.Itoa(balanced)
}

// videoArgs are the encoder's settings: constant quality, no target
// bitrate. The levels aim at the same look on every encoder; a graphics
// card's encoder needs more bits for it than x265 (a 1080p60 sample of
// 45 MB came out at 12.5 MB with x265 at CRF 26, in 34 s, and at 14.8 MB
// with AMF at QP 28/30, in 9 s).
func videoArgs(o EncodeOptions) []string {
	hw, profile := "nv12", "main"
	if o.TenBit {
		hw, profile = "p010le", "main10"
	}
	switch o.Encoder {
	case "libx265":
		pix := "yuv420p"
		if o.TenBit {
			pix = "yuv420p10le"
		}
		return []string{"-c:v", "libx265", "-preset", "fast", "-crf", o.level(22, 26, 30),
			"-pix_fmt", pix, "-x265-params", "log-level=error"}
	case "hevc_nvenc":
		return []string{"-c:v", "hevc_nvenc", "-preset", "p5", "-tune", "hq", "-rc", "vbr",
			"-cq", o.level(24, 28, 31), "-b:v", "0", "-pix_fmt", hw, "-profile:v", profile}
	case "hevc_amf":
		return []string{"-c:v", "hevc_amf", "-usage", "transcoding", "-quality", "balanced",
			"-rc", "cqp", "-qp_i", o.level(24, 28, 31), "-qp_p", o.level(26, 30, 33),
			"-pix_fmt", hw, "-profile:v", profile}
	case "hevc_qsv":
		return []string{"-c:v", "hevc_qsv", "-preset", "medium", "-global_quality", o.level(24, 28, 31),
			"-pix_fmt", hw, "-profile:v", profile}
	case "hevc_videotoolbox":
		return []string{"-c:v", "hevc_videotoolbox", "-q:v", o.level(70, 60, 50),
			"-pix_fmt", hw, "-profile:v", profile}
	}
	return []string{"-c:v", o.Encoder}
}

func encodeArgs(in, out string, o EncodeOptions) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", in,
		// The video, every audio track; subtitles and data streams MP4
		// may not hold are left out.
		"-map", "0:v:0", "-map", "0:a?", "-sn", "-dn"}
	args = append(args, videoArgs(o)...)
	// hvc1 rather than hev1: Apple's players read only that.
	args = append(args, "-tag:v", "hvc1")
	if o.CopyAudio {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-b:a", "192k")
	}
	return append(args, "-movflags", "+faststart", "-progress", "pipe:1", "-nostats", "-f", "mp4", out)
}

// Encode converts in to H.265 in MP4 at out. progress, which may be nil,
// gets the part done, 0 to 1, when duration (in's length) is known. A
// failed or cancelled encode removes out.
func Encode(ctx context.Context, bin, in, out string, o EncodeOptions, duration time.Duration, progress func(float64)) error {
	cmd := exec.CommandContext(ctx, bin, encodeArgs(in, out, o)...)
	hide(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	readProgress(stdout, duration, progress)
	if err := cmd.Wait(); err != nil {
		_ = os.Remove(out)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = "…" + msg[len(msg)-300:]
		}
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("%s: %s", o.Encoder, msg)
	}
	return nil
}

// readProgress follows "-progress pipe:1": key=value lines, among them
// out_time_us, the time encoded so far (out_time_ms, despite its name,
// is microseconds too, in the versions that lack out_time_us).
func readProgress(r io.Reader, duration time.Duration, progress func(float64)) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok || progress == nil || duration <= 0 || (k != "out_time_us" && k != "out_time_ms") {
			continue
		}
		us, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || us < 0 {
			continue
		}
		progress(min(1, float64(us)/float64(duration.Microseconds())))
	}
	_, _ = io.Copy(io.Discard, r)
}

// RemuxMP4 copies in's video and audio into MP4 at out, for a video that
// is H.265 already. out is written in place; a failure removes it.
func RemuxMP4(ctx context.Context, bin, in, out string) error {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", in,
		"-map", "0:v:0", "-map", "0:a?", "-sn", "-dn", "-c", "copy", "-tag:v", "hvc1",
		"-movflags", "+faststart", "-f", "mp4", out}
	cmd := exec.CommandContext(ctx, bin, args...)
	hide(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		_ = os.Remove(out)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("copying into MP4: %s", lastLine(stderr.String()))
	}
	return nil
}
