package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"odm/internal/engine"
	"odm/internal/media"
)

func TestPlayHandsTheVideoToThePlayer(t *testing.T) {
	mgr := engine.NewManager(engine.Settings{Dir: t.TempDir()}, "")
	s := New(mgr)
	h := s.Handler()
	post := func(body string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/downloads", strings.NewReader(body)))
		return w.Code
	}
	if c := post(`{"url":"http://h/v.mp4","play":true}`); c != http.StatusServiceUnavailable {
		t.Fatalf("headless play: %d, want 503", c)
	}
	var played []engine.AddOptions
	s.OnPlay = func(o engine.AddOptions) bool { played = append(played, o); return true }
	if c := post(`{"url":"http://h/v.mp4","play":true,"prompt":true,"headers":{"Referer":"http://h/a"}}`); c != http.StatusAccepted {
		t.Fatalf("play: %d, want 202", c)
	}
	if c := post(`{"url":"http://h/live/master.m3u8","play":true,"stream":"hls"}`); c != http.StatusAccepted {
		t.Fatalf("play stream: %d", c)
	}
	if c := post(`{"url":"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567","play":true}`); c != http.StatusBadRequest {
		t.Fatalf("play magnet: %d, want 400", c)
	}
	if len(played) != 2 || played[0].Headers["Referer"] != "http://h/a" || played[1].Stream == nil || played[1].Stream.Kind != media.KindHLS {
		t.Fatalf("played %+v", played)
	}
	if n := len(mgr.List()); n != 0 {
		t.Fatalf("%d downloads added by playing", n)
	}
}
