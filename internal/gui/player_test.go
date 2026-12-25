package gui

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"odm/internal/mpv"
)

func TestPlacesKeepWhereAVideoWasLeft(t *testing.T) {
	path := filepath.Join(t.TempDir(), "player.json")
	p := openPlaces(path)
	p.set("a", 300, 1000)
	p.set("b", 5, 1000)   // its first seconds
	p.set("c", 990, 1000) // its credits
	p.setLook("volume", 60)
	p = openPlaces(path)
	if p.at("a") != 300 || p.at("b") != 0 || p.at("c") != 0 || p.look().Volume != 60 || p.look().SubScale != 1 {
		t.Fatalf("read back %+v", p.data)
	}
	p.set("a", 0, 0) // closed before it played
	if p.at("a") != 300 {
		t.Fatal("a video that did not play lost its place")
	}
	p.set("a", 999, 1000)
	if p.at("a") != 0 {
		t.Fatal("a video seen to its end keeps its place")
	}
	for i := range maxPlaces + 5 {
		p.set(string(rune('A'+i)), 300, 1000)
	}
	if len(p.data.Places) != maxPlaces {
		t.Fatalf("%d places kept", len(p.data.Places))
	}
}

func TestNaturalCompare(t *testing.T) {
	for _, c := range [][2]string{{"Episode 2.mkv", "Episode 10.mkv"}, {"s01e09", "S01E10"}, {"a", "b"}, {"ep 007", "ep 8"}, {"a", "a1"}} {
		if naturalCompare(c[0], c[1]) >= 0 || naturalCompare(c[1], c[0]) <= 0 {
			t.Errorf("%q does not come before %q", c[0], c[1])
		}
	}
}

func TestPlayerStateFromEvents(t *testing.T) {
	pl := &player{}
	ev := func(name, data string) {
		pl.event(mpv.Event{Event: "property-change", Name: name, Data: json.RawMessage(data)})
	}
	pl.event(mpv.Event{Event: "file-loaded"})
	ev("time-pos", "12.5")
	ev("time-pos", "null")
	ev("paused-for-cache", "true")
	ev("track-list", `[{"id":1,"type":"video","codec":"h264","demux-h":1080,"selected":true},{"id":2,"type":"video","image":true},
		{"id":1,"type":"audio","lang":"ind","codec":"ac3","demux-channel-count":6}]`)
	st := pl.st
	if !st.Loaded || st.Time != 12.5 || !st.Waiting || len(st.Tracks) != 2 || st.Tracks[0].Height != 1080 || st.Tracks[1].Channels != 6 || st.Tracks[1].Lang != "ind" {
		t.Fatalf("%+v", st)
	}
	pl.event(mpv.Event{Event: "end-file", Reason: "error", FileError: "loading failed"})
	if pl.st.Error != "loading failed" {
		t.Fatalf("error %q", pl.st.Error)
	}
}
