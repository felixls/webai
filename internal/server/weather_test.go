package server

// Tests for the weather feature: a fake Open-Meteo/NOAA server exercises
// /api/weather and the weather_forecast tool summary end to end.

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/felixls/webai/config"
)

// fakeWeather serves the geocoding, forecast, air quality and space weather
// endpoints on one httptest server.
func fakeWeather(t *testing.T, knownPlace string) (*server, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("/v1/search", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("name") != knownPlace {
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{
			"name": knownPlace, "latitude": 53.3498, "longitude": -6.2603,
			"country": "Ireland", "admin1": knownPlace,
		}}})
	})

	const hours = 48
	htimes := make([]string, hours)
	for i := 0; i < hours; i++ {
		htimes[i] = fmt.Sprintf("2026-12-31T%02d:00", i%24)
	}
	hoursArr := func(v float64) []float64 {
		out := make([]float64, hours)
		for i := range out {
			out[i] = v
		}
		return out
	}
	mux.HandleFunc("/v1/forecast", func(w http.ResponseWriter, r *http.Request) {
		days := make([]string, 16)
		tmax := make([]float64, 16)
		tmin := make([]float64, 16)
		code := make([]float64, 16)
		sunrise := make([]string, 16)
		sunset := make([]string, 16)
		for i := 0; i < 16; i++ {
			days[i] = fmt.Sprintf("2027-01-%02d", i+1)
			tmax[i] = 9.0
			tmin[i] = 2.0
			code[i] = 61
			sunrise[i] = "2027-01-01T08:41"
			sunset[i] = "2027-01-01T15:52"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"timezone": "Europe/Dublin", "utc_offset_seconds": 0,
			"current": map[string]any{
				"time": "2026-12-31T15:00", "temperature_2m": 7.2,
				"relative_humidity_2m": 87, "apparent_temperature": 3.1,
				"precipitation": 0.3, "weather_code": 61, "pressure_msl": 1002,
				"visibility": 9200, "wind_speed_10m": 24, "wind_direction_10m": 225,
				"wind_gusts_10m": 38, "cloud_cover": 96,
			},
			"hourly": map[string]any{
				"time": htimes, "temperature_2m": hoursArr(7.2),
				"precipitation": hoursArr(0.3), "precipitation_probability": hoursArr(40),
				"relative_humidity_2m": hoursArr(87), "wind_speed_10m": hoursArr(24),
				"wind_direction_10m": hoursArr(225), "weather_code": hoursArr(61),
				"visibility": hoursArr(9200), "pressure_msl": hoursArr(1002),
			},
			"daily": map[string]any{
				"time": days, "weather_code": code,
				"temperature_2m_max": tmax, "temperature_2m_min": tmin,
				"precipitation_sum": hoursArr(4.1)[:16], "precipitation_probability_max": hoursArr(70)[:16],
				"wind_speed_10m_max": hoursArr(45)[:16], "uv_index_max": hoursArr(2)[:16],
				"sunrise": sunrise, "sunset": sunset,
			},
		})
	})

	mux.HandleFunc("/v1/air-quality", func(w http.ResponseWriter, r *http.Request) {
		atimes := make([]string, hours)
		for i := 0; i < hours; i++ {
			atimes[i] = fmt.Sprintf("2026-12-31T%02d:00", i%24)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"hourly": map[string]any{
			"time": atimes, "us_aqi": hoursArr(23), "pm2_5": hoursArr(4.2),
			"pm10": hoursArr(6.1), "ozone": hoursArr(38), "nitrogen_dioxide": hoursArr(12),
		}})
	})

	mux.HandleFunc("/planetary-k-index.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([][]any{
			{"2026-12-31T12:00", 3.7}, {"2026-12-31T15:00", 4.3},
		})
	})
	mux.HandleFunc("/solar-wind/plasma-1-day.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([][]any{
			{"2026-12-31T12:00", 5.1, 412.0, 120000.0},
			{"2026-12-31T15:00", 5.4, 428.0, 110000.0},
		})
	})

	ts := httptest.NewServer(mux)
	srv := &server{cfg: config.Config{
		GeocodeURL:   ts.URL + "/v1/search",
		OpenMeteoURL: ts.URL + "/v1/forecast",
		AirURL:       ts.URL + "/v1/air-quality",
		SwpcURL:      ts.URL,
	}, client: newHTTPClient()}
	return srv, ts
}

func TestSunPosition(t *testing.T) {
	// Dublin, June 21 ~13:00 UTC: sun well up in the sky
	alt, az := sunPosition(53.35, -6.26, time.Date(2026, 6, 21, 13, 0, 0, 0, time.UTC))
	if alt < 45 || alt > 65 {
		t.Errorf("summer noon altitude = %.1f, want 45..65", alt)
	}
	if az < 150 || az > 210 {
		t.Errorf("summer noon azimuth = %.1f, want near south (180)", az)
	}
	// Dublin, December 21 ~12:00 UTC: low winter sun, still southern
	alt, az = sunPosition(53.35, -6.26, time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	if alt > 25 || alt < 5 {
		t.Errorf("winter noon altitude = %.1f, want 5..25", alt)
	}
	if az < 150 || az > 210 {
		t.Errorf("winter noon azimuth = %.1f, want near south (180)", az)
	}
	// midnight: sun below the horizon
	alt, _ = sunPosition(53.35, -6.26, time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
	if alt >= 0 {
		t.Errorf("midnight altitude = %.1f, want negative", alt)
	}
	// sanity: altitude in [-90, 90], azimuth in [0, 360)
	for _, day := range []int{1, 100, 200, 300} {
		a, z := sunPosition(53.35, -6.26, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, day).Add(time.Duration(day)*time.Hour))
		if a < -90.5 || a > 90.5 || z < 0 || z >= 360 || math.IsNaN(a) || math.IsNaN(z) {
			t.Errorf("day %d: alt %.1f az %.1f out of range", day, a, z)
		}
	}
}

func TestWindCardinal(t *testing.T) {
	for deg, want := range map[float64]string{0: "N", 90: "E", 180: "S", 270: "W", 225: "SW", 360: "N"} {
		if got := windCardinal(deg); got != want {
			t.Errorf("windCardinal(%v) = %s, want %s", deg, got, want)
		}
	}
}

func TestWeatherHandler(t *testing.T) {
	srv, ts := fakeWeather(t, "Dublin")
	defer ts.Close()

	// missing place
	rec := httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/weather", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing place: code = %d, want 400", rec.Code)
	}

	// unknown place
	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/weather?place=Nowhere", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unknown place: code = %d, want 502", rec.Code)
	}

	rec = httptest.NewRecorder()
	srv.mux(nil).ServeHTTP(rec, httptest.NewRequest("GET", "/api/weather?place=Dublin", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ok: code = %d, want 200", rec.Code)
	}
	var data map[string]any
	if err := decodeJSON(rec.Body, &data); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if data["place"] != "Dublin" {
		t.Errorf("place = %v, want Dublin", data["place"])
	}
	if data["country"] != "Ireland" {
		t.Errorf("country = %v, want Ireland", data["country"])
	}
	daily, _ := data["daily"].([]any)
	if len(daily) != 16 {
		t.Errorf("daily length = %d, want 16", len(daily))
	}
	hourly, _ := data["hourly"].([]any)
	if len(hourly) != 48 {
		t.Errorf("hourly length = %d, want 48", len(hourly))
	}
	cur, _ := data["current"].(map[string]any)
	if metaFloat(cur, "temperature_2m") != 7.2 {
		t.Errorf("current temp = %v, want 7.2", cur["temperature_2m"])
	}
	air, _ := data["air"].(map[string]any)
	if air == nil || metaFloat(air, "aqi") != 23 {
		t.Errorf("air aqi = %v, want 23", air)
	}
	sp, _ := data["space"].(map[string]any)
	if sp == nil || metaFloat(sp, "kp") != 4.3 || metaFloat(sp, "wind") != 428 {
		t.Errorf("space = %v, want kp 4.3 and wind 428", sp)
	}
	sun, _ := data["sun"].(map[string]any)
	if sun == nil || sun["sunrise"] != "2027-01-01T08:41" {
		t.Errorf("sun = %v, want sunrise set", sun)
	}
}

func TestWeatherTool(t *testing.T) {
	srv, ts := fakeWeather(t, "Dublin")
	defer ts.Close()

	out := srv.weatherTool(httptest.NewRequest("GET", "/", nil), map[string]any{"place": "Dublin"})
	for _, want := range []string{"Dublin", "Ireland", "7°C", "SW", "AQI 23", "Kp 4.3", "428 km/s", "Light rain"} {
		if !strings.Contains(out, want) {
			t.Errorf("tool output missing %q:\n%s", want, out)
		}
	}
	if got := srv.weatherTool(httptest.NewRequest("GET", "/", nil), map[string]any{}); got != "error: missing place" {
		t.Errorf("empty args = %q, want error: missing place", got)
	}
}
