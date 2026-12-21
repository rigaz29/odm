package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"odm/internal/ffmpeg"
)

// Converting a finished video to H.265 in MP4 (Download.Convert).
//
// It runs in finish, once the file is complete and its checksum checked,
// before it takes its name. It never fails a download: when it cannot
// convert (no encoder, no video, ffmpeg's error, a result no smaller) the
// file is kept as it came and ConvertNote says why. Pausing a download
// while it converts stops the conversion the same way; removing it stops
// it and removes the file.
//
// One video converts at a time (convertSlot): encoding takes the whole
// processor or the graphics card's encoder, and two at once would each
// take twice as long.

// ConvertHEVC converts the finished video to H.265 in MP4.
const ConvertHEVC = "hevc"

// convertQualitySetting is Settings.ConvertQuality, read by downloads as
// they finish.
var convertQualitySetting atomic.Pointer[string]

func setConvertQuality(q string) { convertQualitySetting.Store(&q) }

func convertQuality() string {
	if p := convertQualitySetting.Load(); p != nil {
		return *p
	}
	return ""
}

var convertSlot = make(chan struct{}, 1)

// Conversion states (Info.Converting).
const (
	convertWaiting = "waiting" // for the slot, or for ffmpeg-enc to be installed
	convertRunning = "running"
)

// encoderWait bounds how long a finished download waits for an encoder
// to be installed (ODM asked the person) before it is kept unconverted;
// encoderPoll is how often it looks.
var (
	encoderWait = 10 * time.Minute
	encoderPoll = 2 * time.Second
)

// failedEncoders remembers an encoder that failed with a program, by
// "program|encoder|bits": a graphics card's encoder built into ffmpeg
// fails at once where that card is missing, and is not tried again.
var failedEncoders sync.Map

// errConvertStopped is the note of a conversion the person paused.
var errConvertStopped = errors.New("stopped")

// ConvertNotes, the reasons a video was kept as it came (ConvertNote). The
// pages show them in the person's language.
const (
	NoteNoEncoder   = "no-encoder"   // no ffmpeg that encodes H.265
	NoteNoVideo     = "no-video"     // the file holds no video ffmpeg reads
	NoteCompact     = "compact"      // AV1 or VP9 already, about as small
	NoteNotSmaller  = "not-smaller"  // the H.265 file came out no smaller
	NoteStopped     = "stopped"      // paused while converting
	NoteFailedEnc   = "failed"       // ffmpeg failed; ConvertError says how
	NoteAlreadyHEVC = "already-hevc" // H.265 in MP4 already
)

// convertFile converts the finished file dir/name (its .odmpart) when the
// download asks for it, and returns the name it then has; name itself when
// it was kept as it came.
func (d *Download) convertFile(dir, name string) string {
	d.mu.Lock()
	want := d.Convert
	d.mu.Unlock()
	if want != ConvertHEVC {
		return name
	}
	base := d.assemblyContext()
	ctx, cancel := context.WithCancelCause(base)
	d.mu.Lock()
	d.convCancel = func() { cancel(errConvertStopped) }
	d.convState = convertWaiting
	d.convProgress = 0
	d.ConvertNote, d.ConvertError, d.ConvertEncoder = "", "", ""
	d.ConvertedFrom, d.ConvertedTo = 0, 0
	d.mu.Unlock()
	d.notify(true)
	defer func() {
		cancel(nil)
		d.mu.Lock()
		d.convCancel = nil
		d.convState = ""
		d.convProgress = 0
		d.mu.Unlock()
		d.notify(true)
	}()

	newName, note, detail := d.convert(ctx, dir, name)
	if errors.Is(context.Cause(ctx), errConvertStopped) && note != "" {
		note, detail = NoteStopped, ""
	}
	d.mu.Lock()
	d.ConvertNote, d.ConvertError = note, detail
	d.mu.Unlock()
	if note != "" && note != NoteAlreadyHEVC {
		log.Printf("convert %s: kept as it came: %s %s", name, note, detail)
	}
	return newName
}

// convert does convertFile's work and returns the new name, or name and
// the note saying why it was kept.
func (d *Download) convert(ctx context.Context, dir, name string) (string, string, string) {
	select {
	case convertSlot <- struct{}{}:
		defer func() { <-convertSlot }()
	case <-ctx.Done():
		return name, NoteStopped, ""
	}
	bin, encoders, err := d.waitEncoder(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return name, NoteStopped, ""
		}
		return name, NoteNoEncoder, err.Error()
	}
	src := filepath.Join(dir, name) + ".odmpart"
	m, err := ffmpeg.Probe(ctx, bin, src)
	switch {
	case ctx.Err() != nil:
		return name, NoteStopped, ""
	case err != nil:
		return name, NoteNoVideo, err.Error()
	case m.Video == "":
		return name, NoteNoVideo, ""
	case m.Video == "av1" || m.Video == "vp9":
		return name, NoteCompact, m.Video
	}
	newName := strings.TrimSuffix(name, filepath.Ext(name)) + ".mp4"
	out := filepath.Join(dir, newName) + ".odmconv"
	if m.Video == "hevc" {
		if strings.EqualFold(filepath.Ext(name), ".mp4") {
			return name, NoteAlreadyHEVC, ""
		}
		if err := ffmpeg.RemuxMP4(ctx, bin, src, out); err != nil {
			if ctx.Err() != nil {
				return name, NoteStopped, ""
			}
			return name, NoteFailedEnc, err.Error()
		}
		return d.takeConverted(dir, name, newName, src, out, "copy", false)
	}

	d.mu.Lock()
	d.convState = convertRunning
	d.mu.Unlock()
	d.notify(true)
	opts := ffmpeg.EncodeOptions{Quality: convertQuality(), TenBit: m.TenBit(), CopyAudio: m.CopiesAudio()}
	var last error
	for _, enc := range encoders {
		key := fmt.Sprintf("%s|%s|%v", bin, enc, opts.TenBit)
		if _, failed := failedEncoders.Load(key); failed {
			continue
		}
		opts.Encoder = enc
		d.mu.Lock()
		d.ConvertEncoder = enc
		d.convProgress = 0
		d.mu.Unlock()
		d.notify(true)
		err := ffmpeg.Encode(ctx, bin, src, out, opts, m.Duration, func(p float64) {
			d.mu.Lock()
			d.convProgress = p
			d.mu.Unlock()
			d.notify(false)
		})
		if err == nil {
			return d.takeConverted(dir, name, newName, src, out, enc, true)
		}
		if ctx.Err() != nil {
			return name, NoteStopped, ""
		}
		log.Printf("convert %s: %v", name, err)
		last = err
		if enc != "libx265" {
			failedEncoders.Store(key, true)
		}
	}
	if last == nil {
		last = errors.New("no encoder worked")
	}
	return name, NoteFailedEnc, last.Error()
}

// takeConverted puts the converted file out in place of the download's
// file src, under newName, unless it is no smaller (when smaller, which an
// encode is meant to be, is asked for).
func (d *Download) takeConverted(dir, name, newName, src, out, enc string, smaller bool) (string, string, string) {
	from, err := os.Stat(src)
	if err != nil {
		os.Remove(out)
		return name, NoteFailedEnc, err.Error()
	}
	to, err := os.Stat(out)
	if err != nil {
		return name, NoteFailedEnc, err.Error()
	}
	if smaller && to.Size() >= from.Size() {
		os.Remove(out)
		return name, NoteNotSmaller, ""
	}
	if d.isRemoved() {
		os.Remove(out)
		return name, "", ""
	}
	if err := os.Remove(src); err != nil {
		os.Remove(out)
		return name, NoteFailedEnc, err.Error()
	}
	if err := renameRetry(out, filepath.Join(dir, newName)+".odmpart"); err != nil {
		// The original is gone; the converted file is all there is.
		return name, NoteFailedEnc, err.Error()
	}
	d.mu.Lock()
	d.FileName = newName
	d.ConvertedFrom, d.ConvertedTo = from.Size(), to.Size()
	d.ConvertEncoder = enc
	d.mu.Unlock()
	return newName, "", ""
}

// waitEncoder finds an ffmpeg that encodes H.265. When there is none and
// ODM can download ffmpeg-enc, it asks for it (EnsureTool) and waits for
// it, up to encoderWait.
func (d *Download) waitEncoder(ctx context.Context) (string, []string, error) {
	bin, list, err := ffmpeg.LocateEncoder(ctx, ffmpegConfigured())
	if err == nil || EnsureTool == nil {
		return bin, list, err
	}
	if _, eerr := EnsureTool(ctx, "ffmpeg-enc"); eerr != nil && !waitsForInstall(eerr) {
		return "", nil, fmt.Errorf("%w; %v", err, eerr)
	}
	deadline := time.NewTimer(encoderWait)
	defer deadline.Stop()
	tick := time.NewTicker(encoderPoll)
	defer tick.Stop()
	for {
		if bin, list, err = ffmpeg.LocateEncoder(ctx, ffmpegConfigured()); err == nil {
			return bin, list, nil
		}
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-deadline.C:
			return "", nil, err
		case <-tick.C:
		}
	}
}

// WaitsForInstall reports whether err from EnsureTool means ODM asked the
// person to install the tool, which may come in a moment. Set by main (the
// tools package's errors); nil treats every error as final.
var WaitsForInstall func(err error) bool

func waitsForInstall(err error) bool { return WaitsForInstall != nil && WaitsForInstall(err) }

// stopConverting stops a conversion in progress, keeping the file as it
// came (Pause).
func (d *Download) stopConverting() {
	d.mu.Lock()
	stop := d.convCancel
	d.mu.Unlock()
	if stop != nil {
		stop()
	}
}
