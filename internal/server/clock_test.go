package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/felixls/webai/config"
)

// fakeGeocode stubs the Open-Meteo geocoding API for the clock widget.
func fakeGeocode(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		switch strings.ToLower(name) {
		case "dublin":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{
				{"name": "Dublin", "latitude": 53.3498, "longitude": -6.2603, "country": "Ireland", "timezone": "Europe/Dublin"},
			}})
		case "tokyo":
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{
				{"name": "Tokyo", "latitude": 35.6895, "longitude": 139.6917, "country": "Japan", "timezone": "Asia/Tokyo"},
			}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{}})
		}
	})
	return httptest.NewServer(mux)
}

func TestClockHandler(t *testing.T) {
	ts := fakeGeocode(t)
	defer ts.Close()
	srv := &server{cfg: config.Config{GeocodeURL: ts.URL}, client: newHTTPClient()}

	// missing places is a 400
	rec := httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/clock", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing places: got %d want 400", rec.Code)
	}

	// unknown places only is a 502
	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/clock?places=Atlantis", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unknown places: got %d want 502", rec.Code)
	}

	// mixed list: unknown dropped, order preserved
	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/clock?places=Dublin,Atlantis,Tokyo", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("mixed: got %d want 200: %s", rec.Code, rec.Body.String())
	}
	var data clockData
	if err := decodeJSON(rec.Body, &data); err != nil {
		t.Fatalf("decode payload: %s", err)
	}
	if len(data.Places) != 2 {
		t.Fatalf("mixed: got %d places want 2: %+v", len(data.Places), data.Places)
	}
	if data.Places[0].Label != "Dublin" || data.Places[0].Timezone != "Europe/Dublin" {
		t.Errorf("first place: %+v", data.Places[0])
	}
	if data.Places[0].Country != "Ireland" {
		t.Errorf("country: %q", data.Places[0].Country)
	}
	if data.Places[1].Label != "Tokyo" || data.Places[1].Timezone != "Asia/Tokyo" {
		t.Errorf("second place: %+v", data.Places[1])
	}
	// day is a snapshot bool; just make sure both were resolved without panic
	_ = data.Places[0].Day
	_ = data.Places[1].Day
}
