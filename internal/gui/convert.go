package gui

import (
	"context"
	"strings"
	"time"

	"odm/internal/engine"
	"odm/internal/ffmpeg"
	"odm/internal/tools"
)

// convertOption is the engine's Convert for the window's choice.
func convertOption(choice string) string {
	if choice == engine.ConvertHEVC {
		return engine.ConvertHEVC
	}
	return ""
}

// ConvertStatus says whether a video can be converted to H.265 here, for
// the New Download window's Convert row. State is "ready" (Encoders are
// the H.265 encoders of the ffmpeg at Path, the graphics cards' first),
// "install" (ODM can download ffmpeg-enc) or "missing" (an ffmpeg with
// an H.265 encoder has to be installed).
type ConvertStatus struct {
	State    string   `json:"state"`
	Path     string   `json:"path"`
	Encoders []string `json:"encoders"`
}

// ConvertStatus looks for an ffmpeg that encodes H.265.
func (s *Service) ConvertStatus() ConvertStatus {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	bin, list, err := ffmpeg.LocateEncoder(ctx, s.mgr.Settings().FFmpegPath)
	if err == nil {
		return ConvertStatus{State: "ready", Path: bin, Encoders: list}
	}
	if tools.FFmpegEnc().Supported() && s.tools() != nil {
		return ConvertStatus{State: "install"}
	}
	return ConvertStatus{State: "missing"}
}

// convertQualityOf is q when it is a quality, else the default.
func convertQualityOf(q string) string {
	switch q {
	case ffmpeg.QualityHigh, ffmpeg.QualitySmall:
		return q
	}
	return ffmpeg.QualityBalanced
}

// encoderStatus is ffmpeg-enc's ToolStatus: only ODM's own copy.
func encoderStatus() ToolStatus {
	bin := tools.Find(ffmpeg.EncoderName())
	if bin == "" {
		return ToolStatus{State: "missing"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	v, err := ffmpeg.Version(ctx, bin)
	if err != nil {
		return ToolStatus{State: "broken", Path: bin, Error: err.Error()}
	}
	v, _, _ = strings.Cut(v, " Copyright")
	return ToolStatus{State: "found", Path: bin, Version: v}
}
