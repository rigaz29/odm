package engine

import (
	"context"
	"strings"

	"odm/internal/ytdlp"
)

// SitePlay is what to watch a video page in without downloading it:
// the address a player reads (Playlist: an HLS playlist), what to fetch
// it with, and the video's title.
type SitePlay struct {
	Title    string
	URL      string
	Headers  map[string]string
	Playlist bool
}

// PlaySite has yt-dlp read page, signed in as for a download, for the
// format a player reading one address plays (ytdlp.Video.Playable).
// Without yt-dlp the error matches ErrNoYtDlp.
func (m *Manager) PlaySite(ctx context.Context, page string) (*SitePlay, error) {
	bin, err := locateYtDlp(ctx)
	if err != nil {
		return nil, err
	}
	v, err := probeSite(ctx, bin, strings.TrimSpace(page))
	if err != nil {
		return nil, err
	}
	if v.LiveStatus == "is_upcoming" {
		return nil, refusal("this live stream has not started yet")
	}
	addr, headers, hls, ok := v.Playable()
	if !ok {
		return nil, refusal("this page has no format a player can read at one address; open it in mpv, or download it")
	}
	return &SitePlay{Title: v.Title, URL: addr, Headers: headers, Playlist: hls}, nil
}

// YtDlpPath is the yt-dlp ODM uses, "" when there is none yet: a player
// that reads video pages itself (mpv) is pointed at it.
func YtDlpPath() string {
	bin, err := ytdlp.Locate(ytdlpConfigured())
	if err != nil {
		return ""
	}
	return bin
}
