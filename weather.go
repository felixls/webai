package main

// Weather data from keyless public APIs: Open-Meteo (geocoding, forecast and
// air quality) plus NOAA SWPC for space weather. The weather_forecast tool
// feeds the model a compact summary and GET /api/weather feeds the browser
// widget the hourly/daily series and tiles it renders.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// weather cache: forecasts move slowly, so repeat lookups of the same place
// are served from memory for a while.
type weatherCacheEntry struct {
	at      time.Time
	payload map[string]any
}

var (
	weatherCacheMu sync.Mutex
	weatherCache   = map[string]weatherCacheEntry{}
)

const weatherTTL = 10 * time.Minute

// keyless public APIs used for weather; overridable via config for tests.
const (
	defaultGeocodeURL   = "https://geocoding-api.open-meteo.com/v1/search"
	defaultOpenMeteoURL = "https://api.open-meteo.com/v1/forecast"
	defaultAirURL       = "https://air-quality-api.open-meteo.com/v1/air-quality"
	defaultSWPCURL      = "https://services.swpc.noaa.gov/products"
)

// weatherCodes maps WMO weather interpretation codes to a description and an
// emoji the UI shows next to them.
var weatherCodes = map[int][2]string{
	0:  {"Clear sky", "☀️"},
	1:  {"Mainly clear", "🌤️"},
	2:  {"Partly cloudy", "⛅"},
	3:  {"Overcast", "☁️"},
	45: {"Fog", "🌫️"},
	48: {"Rime fog", "🌫️"},
	51: {"Light drizzle", "🌦️"},
	53: {"Drizzle", "🌦️"},
	55: {"Dense drizzle", "🌧️"},
	56: {"Freezing drizzle", "🌧️"},
	57: {"Dense freezing drizzle", "🌧️"},
	61: {"Light rain", "🌦️"},
	63: {"Rain", "🌧️"},
	65: {"Heavy rain", "🌧️"},
	66: {"Freezing rain", "🌧️"},
	67: {"Heavy freezing rain", "🌧️"},
	71: {"Light snow", "🌨️"},
	73: {"Snow", "🌨️"},
	75: {"Heavy snow", "❄️"},
	77: {"Snow grains", "🌨️"},
	80: {"Light showers", "🌦️"},
	81: {"Showers", "🌧️"},
	82: {"Heavy showers", "🌧️"},
	85: {"Snow showers", "🌨️"},
	86: {"Heavy snow showers", "❄️"},
	95: {"Thunderstorm", "⛈️"},
	96: {"Thunderstorm, hail", "⛈️"},
	99: {"Thunderstorm, heavy hail", "⛈️"},
}

func weatherCodeInfo(code int) (string, string) {
	if v, ok := weatherCodes[code]; ok {
		return v[0], v[1]
	}
	return "Unknown", "❔"
}

// windCardinal converts a bearing in degrees to a 16-point compass label.
func windCardinal(deg float64) string {
	dirs := []string{"N", "NNE", "NE", "ENE", "E", "ESE", "SE", "SSE",
		"S", "SSW", "SW", "WSW", "W", "WNW", "NW", "NNW"}
	i := int(math.Mod(deg+11.25, 360) / 22.5)
	return dirs[i%16]
}

// sunPosition returns the sun's altitude and azimuth in degrees for a
// location at an instant (low-precision NOAA algorithm, good to ~0.1°).
func sunPosition(lat, lon float64, t time.Time) (alt, az float64) {
	d2r := math.Pi / 180
	r2d := 180 / math.Pi
	jd := float64(t.UnixNano())/86400e9 + 2440587.5 // unix epoch = JD 2440587.5
	n := jd - 2451545.0                             // days since J2000
	mod := func(v, m float64) float64 { return math.Mod(math.Mod(v, m)+m, m) }

	meanLong := mod(280.460+0.9856474*n, 360)
	meanAnom := mod(357.528+0.9900736*n, 360) * d2r
	lambda := (meanLong + 1.915*math.Sin(meanAnom) + 0.020*math.Sin(2*meanAnom)) * d2r
	eps := 23.439 * d2r

	ra := math.Atan2(math.Cos(eps)*math.Sin(lambda), math.Cos(lambda))
	dec := math.Asin(math.Sin(eps) * math.Sin(lambda))

	gmst := mod(280.46061837+360.98564736629*(jd-2451545.0), 360) * d2r
	h := mod(gmst/d2r+lon-ra/d2r, 360) * d2r

	latR := lat * d2r
	alt = math.Asin(math.Sin(dec)*math.Sin(latR) + math.Cos(dec)*math.Cos(latR)*math.Cos(h))
	az = math.Mod(math.Atan2(math.Sin(h), math.Cos(h)*math.Sin(latR)-math.Tan(dec)*math.Cos(latR))*r2d+180, 360)
	return alt * r2d, az
}

type geocodeResp struct {
	Results []struct {
		Name      string  `json:"name"`
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Country   string  `json:"country"`
		Admin1    string  `json:"admin1"`
	} `json:"results"`
}

type forecastResp struct {
	Timezone  string         `json:"timezone"`
	UTCOffset int            `json:"utc_offset_seconds"`
	Current   map[string]any `json:"current"`
	Hourly    struct {
		Time                     []string  `json:"time"`
		Temperature2m            []float64 `json:"temperature_2m"`
		Precipitation            []float64 `json:"precipitation"`
		PrecipitationProbability []float64 `json:"precipitation_probability"`
		RelativeHumidity2m       []float64 `json:"relative_humidity_2m"`
		WindSpeed10m             []float64 `json:"wind_speed_10m"`
		WindDirection10m         []float64 `json:"wind_direction_10m"`
		WeatherCode              []float64 `json:"weather_code"`
		Visibility               []float64 `json:"visibility"`
		PressureMsl              []float64 `json:"pressure_msl"`
	} `json:"hourly"`
	Daily struct {
		Time                        []string  `json:"time"`
		WeatherCode                 []float64 `json:"weather_code"`
		Temperature2mMax            []float64 `json:"temperature_2m_max"`
		Temperature2mMin            []float64 `json:"temperature_2m_min"`
		PrecipitationSum            []float64 `json:"precipitation_sum"`
		PrecipitationProbabilityMax []float64 `json:"precipitation_probability_max"`
		WindSpeed10mMax             []float64 `json:"wind_speed_10m_max"`
		UvIndexMax                  []float64 `json:"uv_index_max"`
		Sunrise                     []string  `json:"sunrise"`
		Sunset                      []string  `json:"sunset"`
	} `json:"daily"`
}

type airQualityResp struct {
	Hourly struct {
		Time            []string  `json:"time"`
		UsAqi           []float64 `json:"us_aqi"`
		Pm25            []float64 `json:"pm2_5"`
		Pm10            []float64 `json:"pm10"`
		Ozone           []float64 `json:"ozone"`
		NitrogenDioxide []float64 `json:"nitrogen_dioxide"`
	} `json:"hourly"`
}

// fetchJSON does one GET against an API base and decodes the body into v.
func (s *server) fetchJSON(r *http.Request, base, path string, timeout time.Duration, v any) error {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", yahooUserAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", base, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(v)
}

func orDefault(base, def string) string {
	if v := strings.TrimSpace(base); v != "" {
		return v
	}
	return def
}

// weatherData geocodes the place, pulls forecast and air quality, samples
// space weather and computes the sun position; all best-effort parts degrade
// to nil instead of failing the request.
func (s *server) weatherData(r *http.Request, place string) (map[string]any, error) {
	key := strings.ToLower(strings.TrimSpace(place))
	weatherCacheMu.Lock()
	if e, ok := weatherCache[key]; ok && time.Since(e.at) < weatherTTL {
		weatherCacheMu.Unlock()
		return e.payload, nil
	}
	weatherCacheMu.Unlock()

	// 1. geocode the place name
	var geo geocodeResp
	gbase := orDefault(s.cfg.geocodeURL, defaultGeocodeURL)
	gquery := url.Values{"name": {place}, "count": {"1"}, "language": {"en"}, "format": {"json"}}.Encode()
	if err := s.fetchJSON(r, gbase, "?"+gquery, 15*time.Second, &geo); err != nil {
		return nil, err
	}
	if len(geo.Results) == 0 {
		return nil, fmt.Errorf("unknown place %q", place)
	}
	g := geo.Results[0]
	lat, lon := g.Latitude, g.Longitude

	// 2. forecast: now + 72h hourly + 16 days daily, in the place's timezone
	q := url.Values{}
	q.Set("latitude", fmt.Sprintf("%g", lat))
	q.Set("longitude", fmt.Sprintf("%g", lon))
	q.Set("timezone", "auto")
	q.Set("forecast_days", "16")
	q.Set("current", "temperature_2m,relative_humidity_2m,apparent_temperature,precipitation,weather_code,pressure_msl,visibility,wind_speed_10m,wind_direction_10m,wind_gusts_10m,cloud_cover")
	q.Set("hourly", "temperature_2m,precipitation_probability,precipitation,relative_humidity_2m,wind_speed_10m,wind_direction_10m,weather_code,visibility,pressure_msl")
	q.Set("daily", "weather_code,temperature_2m_max,temperature_2m_min,precipitation_sum,precipitation_probability_max,wind_speed_10m_max,uv_index_max,sunrise,sunset")
	var fc forecastResp
	fcBase := orDefault(s.cfg.openMeteoURL, defaultOpenMeteoURL)
	if err := s.fetchJSON(r, fcBase, "?"+q.Encode(), 20*time.Second, &fc); err != nil {
		return nil, err
	}
	cur := fc.Current
	curTime, _ := cur["time"].(string)

	// 3. air quality at the current hour (best effort)
	var air map[string]any
	var aq airQualityResp
	aqBase := orDefault(s.cfg.airURL, defaultAirURL)
	aqQuery := url.Values{
		"latitude": {fmt.Sprintf("%g", lat)}, "longitude": {fmt.Sprintf("%g", lon)},
		"timezone": {"auto"}, "forecast_days": {"2"},
		"hourly": {"us_aqi,pm2_5,pm10,ozone,nitrogen_dioxide"},
	}.Encode()
	if err := s.fetchJSON(r, aqBase, "?"+aqQuery, 15*time.Second, &aq); err == nil {
		idx := len(aq.Hourly.Time) - 1
		for i, t := range aq.Hourly.Time {
			if curTime != "" && t <= curTime {
				idx = i
			} else {
				break
			}
		}
		if idx >= 0 && idx < len(aq.Hourly.Time) && idx < len(aq.Hourly.UsAqi) {
			air = map[string]any{
				"aqi": aq.Hourly.UsAqi[idx], "pm25": aq.Hourly.Pm25[idx],
				"pm10": aq.Hourly.Pm10[idx], "ozone": aq.Hourly.Ozone[idx],
				"no2": aq.Hourly.NitrogenDioxide[idx], "time": aq.Hourly.Time[idx],
			}
		}
	}

	// 4. space weather (best effort): latest planetary Kp and solar wind
	var space map[string]any
	swBase := orDefault(s.cfg.swpcURL, defaultSWPCURL)
	var kpRows [][]any
	if err := s.fetchJSON(r, swBase, "/planetary-k-index.json", 15*time.Second, &kpRows); err == nil && len(kpRows) > 1 {
		row := kpRows[len(kpRows)-1]
		if len(row) >= 2 {
			if kp, ok := row[1].(float64); ok {
				tag, _ := row[0].(string)
				space = map[string]any{"kp": kp, "kpTime": tag}
			}
		}
	}
	var swRows [][]any
	if err := s.fetchJSON(r, swBase, "/solar-wind/plasma-1-day.json", 15*time.Second, &swRows); err == nil && len(swRows) > 1 {
		row := swRows[len(swRows)-1]
		if len(row) >= 3 {
			sp, _ := row[2].(float64)
			dn, _ := row[1].(float64)
			if space == nil {
				space = map[string]any{}
			}
			space["wind"] = sp
			space["density"] = dn
		}
	}

	// 5. hourly capped at 72h and daily trimmed to what the widget shows
	const hourlyCap = 72
	h := fc.Hourly
	n := len(h.Time)
	if n > hourlyCap {
		n = hourlyCap
	}
	var hourly []map[string]any
	for i := 0; i < n; i++ {
		hourly = append(hourly, map[string]any{
			"time":       h.Time[i],
			"temp":       h.Temperature2m[i],
			"precip":     h.Precipitation[i],
			"precipProb": h.PrecipitationProbability[i],
			"humidity":   h.RelativeHumidity2m[i],
			"wind":       h.WindSpeed10m[i],
			"windDir":    h.WindDirection10m[i],
			"code":       int(h.WeatherCode[i]),
			"visibility": h.Visibility[i],
			"pressure":   h.PressureMsl[i],
		})
	}
	var daily []map[string]any
	d := fc.Daily
	for i := 0; i < len(d.Time) && i < 16; i++ {
		desc, icon := weatherCodeInfo(int(d.WeatherCode[i]))
		row := map[string]any{
			"date": d.Time[i], "code": int(d.WeatherCode[i]),
			"desc": desc, "icon": icon,
			"tmax": d.Temperature2mMax[i], "tmin": d.Temperature2mMin[i],
			"precipSum": d.PrecipitationSum[i], "precipProb": d.PrecipitationProbabilityMax[i],
			"windMax": d.WindSpeed10mMax[i], "uvMax": d.UvIndexMax[i],
		}
		if i < len(d.Sunrise) {
			row["sunrise"] = d.Sunrise[i]
		}
		if i < len(d.Sunset) {
			row["sunset"] = d.Sunset[i]
		}
		daily = append(daily, row)
	}

	// 6. sun position right now, plus rise/set from today
	alt, az := sunPosition(lat, lon, time.Now())
	sun := map[string]any{"altitude": math.Round(alt*10) / 10, "azimuth": math.Round(az*10) / 10}
	if len(d.Time) > 0 {
		sun["sunrise"] = d.Sunrise[0]
		sun["sunset"] = d.Sunset[0]
	}

	placeName := g.Name
	if g.Admin1 != "" && g.Admin1 != g.Name {
		placeName = g.Name + ", " + g.Admin1
	}

	payload := map[string]any{
		"place":     placeName,
		"country":   g.Country,
		"timezone":  fc.Timezone,
		"utcOffset": fc.UTCOffset,
		"lat":       lat,
		"lon":       lon,
		"localTime": curTime,
		"current":   cur,
		"hourly":    hourly,
		"daily":     daily,
		"air":       air,
		"sun":       sun,
		"space":     space,
	}

	weatherCacheMu.Lock()
	weatherCache[key] = weatherCacheEntry{at: time.Now(), payload: payload}
	weatherCacheMu.Unlock()
	return payload, nil
}

func (s *server) handleWeather(w http.ResponseWriter, r *http.Request) {
	place := strings.TrimSpace(r.URL.Query().Get("place"))
	if place == "" {
		writeError(w, http.StatusBadRequest, "missing place", "weather")
		return
	}
	data, err := s.weatherData(r, place)
	if err != nil {
		writeError(w, http.StatusBadGateway, "open-meteo unreachable: "+err.Error(), "weather")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

// weatherTool renders the compact model-facing summary for one place.
func (s *server) weatherTool(r *http.Request, args map[string]any) string {
	place, _ := args["place"].(string)
	place = strings.TrimSpace(place)
	if place == "" {
		return "error: missing place"
	}
	data, err := s.weatherData(r, place)
	if err != nil {
		return "error: " + err.Error()
	}
	var b strings.Builder
	cur, _ := data["current"].(map[string]any)
	fmt.Fprintf(&b, "%s (%s) as of %s local time\n", data["place"], data["country"], data["localTime"])
	if cur != nil {
		fmt.Fprintf(&b, "now: %.0f°C %s, feels like %.0f°C; humidity %.0f%%, wind %.0f km/h %s (gusts %.0f), pressure %.0f hPa, visibility %.1f km, cloud %.0f%%\n",
			metaFloat(cur, "temperature_2m"), descOf(cur), metaFloat(cur, "apparent_temperature"),
			metaFloat(cur, "relative_humidity_2m"), metaFloat(cur, "wind_speed_10m"),
			windCardinal(metaFloat(cur, "wind_direction_10m")), metaFloat(cur, "wind_gusts_10m"),
			metaFloat(cur, "pressure_msl"), metaFloat(cur, "visibility")/1000, metaFloat(cur, "cloud_cover"))
	}
	if sun, _ := data["sun"].(map[string]any); sun != nil {
		fmt.Fprintf(&b, "sun: rises %v, sets %v; altitude %.0f°, azimuth %.0f°\n", sun["sunrise"], sun["sunset"],
			metaFloat(sun, "altitude"), metaFloat(sun, "azimuth"))
	}
	if air, _ := data["air"].(map[string]any); air != nil {
		fmt.Fprintf(&b, "air quality: US AQI %.0f (pm2.5 %.1f, pm10 %.1f, ozone %.0f)\n",
			metaFloat(air, "aqi"), metaFloat(air, "pm25"), metaFloat(air, "pm10"), metaFloat(air, "ozone"))
	}
	if sp, _ := data["space"].(map[string]any); sp != nil {
		fmt.Fprintf(&b, "space weather: Kp %.1f, solar wind %.0f km/s\n", metaFloat(sp, "kp"), metaFloat(sp, "wind"))
	}
	if daily, _ := data["daily"].([]map[string]any); daily != nil {
		b.WriteString("forecast:")
		for i, dm := range daily {
			if i >= 7 {
				break
			}
			fmt.Fprintf(&b, "\n  %s %s %s %.0f..%.0f°C, rain %.0f mm (%.0f%%), wind up to %.0f km/h, UV %.0f",
				dm["date"], dm["icon"], dm["desc"], metaFloat(dm, "tmin"), metaFloat(dm, "tmax"),
				metaFloat(dm, "precipSum"), metaFloat(dm, "precipProb"), metaFloat(dm, "windMax"), metaFloat(dm, "uvMax"))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// descOf describes a WMO code stored in a decoded current map.
func descOf(cur map[string]any) string {
	desc, _ := weatherCodeInfo(int(metaFloat(cur, "weather_code")))
	return desc
}
