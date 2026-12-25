package gui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"time"
)

// places is player.json: where each video was left, and the volume and
// subtitle size used last. A video is kept by a hash of its address, not
// by the address: the file does not list what was watched.
type places struct {
	path string
	mu   sync.Mutex
	data placesFile
}

type placesFile struct {
	Look   playerLook       `json:"look"`
	Places map[string]place `json:"places"`
}

type playerLook struct {
	Volume   float64 `json:"volume"`
	SubScale float64 `json:"sub_scale"`
}

type place struct {
	At   float64   `json:"at"`
	When time.Time `json:"when"`
}

const (
	maxPlaces = 200
	// A video left in its first seconds, or in its credits, starts over.
	placeMin  = 20.0
	placeTail = 0.95
)

func openPlaces(path string) *places {
	p := &places{path: path}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &p.data)
	}
	if p.data.Places == nil {
		p.data.Places = map[string]place{}
	}
	if l := &p.data.Look; l.Volume <= 0 || l.Volume > 150 {
		l.Volume = 100
	}
	if l := &p.data.Look; l.SubScale < 0.3 || l.SubScale > 4 {
		l.SubScale = 1
	}
	return p
}

// placeKey names a video in player.json.
func placeKey(p *playing) string {
	name := "u:" + p.opts.URL
	if p.local != nil {
		name = "t:" + p.local.ID() + ":" + strconv.Itoa(p.local.Index())
	}
	h := sha256.Sum256([]byte(name))
	return hex.EncodeToString(h[:12])
}

func (p *places) at(key string) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.data.Places[key].At
}

func (p *places) look() playerLook {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.data.Look
}

func (p *places) setLook(name string, v float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if name == "volume" {
		p.data.Look.Volume = v
	} else {
		p.data.Look.SubScale = v
	}
	p.saveLocked()
}

// set keeps seconds as the place in key, or forgets it near either end.
func (p *places) set(key string, seconds, duration float64) {
	if seconds <= 0 {
		return // it did not get to play
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if seconds < placeMin || duration <= 0 || seconds > duration*placeTail {
		if _, ok := p.data.Places[key]; !ok {
			return
		}
		delete(p.data.Places, key)
	} else {
		p.data.Places[key] = place{At: seconds, When: time.Now()}
	}
	for len(p.data.Places) > maxPlaces {
		oldest := ""
		for k, v := range p.data.Places {
			if oldest == "" || v.When.Before(p.data.Places[oldest].When) {
				oldest = k
			}
		}
		delete(p.data.Places, oldest)
	}
	p.saveLocked()
}

func (p *places) saveLocked() {
	b, err := json.Marshal(p.data)
	if err != nil {
		return
	}
	tmp := p.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, p.path)
	}
}
