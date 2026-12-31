package server

// World-clock backend: resolves place names through the same Open-Meteo
// geocoding service the weather feature uses and reports each place's IANA
// timezone plus a day/night snapshot computed with the local sunPosition, so
// the browser can run live clocks without talking to another service.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/felixls/webai/config"
)

// clock cache: zones and day/night barely move; repeat lookups of the same
// place list are served from memory for a while.
type clockCacheEntry struct {
	at   time.Time
	data clockData
}

var (
	clockCacheMu sync.Mutex
	clockCache   = map[string]clockCacheEntry{}
)

const clockTTL = 10 * time.Minute

// maxClockPlaces caps how many zones one fence may ask for.
const maxClockPlaces = 8

// clockPlace is one resolved row of a /api/clock payload. Day is a snapshot
// taken at request time (sun altitude > 0); the browser ticks the time itself.
type clockPlace struct {
	Query    string  `json:"query"`
	Label    string  `json:"label"`
	Country  string  `json:"country"`
	Timezone string  `json:"timezone"`
	Lat      float64 `json:"lat"`
	Lon      float64 `json:"lon"`
	Day      bool    `json:"day"`
}

// clockData is the wire payload of GET /api/clock.
type clockData struct {
	Places []clockPlace `json:"places"`
}

// clockPlaces resolves a comma-separated place list concurrently, keeping the
// input order and dropping places the geocoder does not know.
func (s *server) clockPlaces(r *http.Request, places string) (*clockData, error) {
	key := strings.ToLower(strings.TrimSpace(places))
	clockCacheMu.Lock()
	if e, ok := clockCache[key]; ok && time.Since(e.at) < clockTTL {
		clockCacheMu.Unlock()
		data := e.data
		return &data, nil
	}
	clockCacheMu.Unlock()

	var names []string
	for _, p := range strings.Split(places, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			names = append(names, p)
		}
		if len(names) >= maxClockPlaces {
			break
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no places")
	}

	out := make([]clockPlace, len(names))
	var mu sync.Mutex
	var wg sync.WaitGroup
	now := time.Now()
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			var geo geocodeResp
			q := "?" + url.Values{
				"name": {name}, "count": {"1"}, "language": {"en"}, "format": {"json"},
			}.Encode()
			gbase := orDefault(s.cfg.GeocodeURL, config.DefaultGeocodeURL)
			if err := s.fetchJSON(r, gbase, q, 10*time.Second, &geo); err != nil {
				return
			}
			if len(geo.Results) == 0 {
				return
			}
			g := geo.Results[0]
			tz := g.Timezone
			if tz == "" {
				tz = "UTC"
			}
			alt, _ := sunPosition(g.Latitude, g.Longitude, now)
			mu.Lock()
			out[i] = clockPlace{
				Query:    name,
				Label:    g.Name,
				Country:  g.Country,
				Timezone: tz,
				Lat:      g.Latitude,
				Lon:      g.Longitude,
				Day:      alt > 0,
			}
			mu.Unlock()
		}(i, name)
	}
	wg.Wait()

	var data clockData
	for _, p := range out {
		if p.Label != "" {
			data.Places = append(data.Places, p)
		}
	}
	if len(data.Places) == 0 {
		return nil, fmt.Errorf("unknown places %q", places)
	}
	clockCacheMu.Lock()
	clockCache[key] = clockCacheEntry{at: time.Now(), data: data}
	clockCacheMu.Unlock()
	return &data, nil
}

// handleClock serves GET /api/clock?places=Dublin,Tokyo for the clock widget.
func (s *server) handleClock(w http.ResponseWriter, r *http.Request) {
	places := r.URL.Query().Get("places")
	if strings.TrimSpace(places) == "" {
		writeError(w, http.StatusBadRequest, "places is required", "")
		return
	}
	data, err := s.clockPlaces(r, places)
	if err != nil {
		writeError(w, http.StatusBadGateway, "geocoding: "+err.Error(), "")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}
