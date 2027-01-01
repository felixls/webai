// Package config holds the webai runtime configuration: every field is a
// flag with an env-var fallback, following the memento/moneyflow layout
// (thin root main.go, cmd entry point, config and internal packages).
package config

import (
	"flag"
	"os"
	"time"
)

// Default upstream URLs and addresses; flags and env vars override them.
const (
	DefaultListen         = ":8090"
	DefaultEngine         = "http://localhost:8080"
	DefaultSearchURL      = ""
	DefaultTTSURL         = ""
	DefaultSTTURL         = "whisper.example.com:10300"
	DefaultYahooURL       = "https://query1.finance.yahoo.com"
	DefaultGeocodeURL     = "https://geocoding-api.open-meteo.com/v1/search"
	DefaultOpenMeteoURL   = "https://api.open-meteo.com/v1/forecast"
	DefaultAirURL         = "https://air-quality-api.open-meteo.com/v1/air-quality"
	DefaultSWPCURL        = "https://services.swpc.noaa.gov/products"
	DefaultProductShops   = "amazon.co.uk,amazon.de,amazon.it,ebay.ie,idealo.eu"
	DefaultMealURL        = "https://www.themealdb.com/api/json/v1/1"
	DefaultWikiURL        = "https://en.wikipedia.org/api/rest_v1"
	DefaultOpenLibraryURL = "https://openlibrary.org"
	DefaultTvmazeURL      = "https://www.tvmaze.com"
	DefaultCoverURL       = "https://covers.openlibrary.org/b/id"
	DefaultMementoURL     = ""
	DefaultPyBoxURL       = "http://localhost:8091"
)

// Config is the runtime configuration; every field maps to a flag with an
// env-var fallback (see RegisterFlags).
type Config struct {
	Listen         string
	Engine         string
	APIKey         string
	Cmd            string
	SearchURL      string
	TTSURL         string
	TTSKey         string
	STTURL         string
	YahooURL       string
	GeocodeURL     string
	OpenMeteoURL   string
	AirURL         string
	SwpcURL        string
	ProductShops   string
	MealURL        string
	WikiURL        string
	OpenLibraryURL string
	TvmazeURL      string
	CoverURL       string
	MementoURL     string
	PyBoxURL       string
	PyBoxTimeout   time.Duration
}

// EnvOr returns the env var when set, else the default.
func EnvOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// EnvDurationOr parses the env var as a Go duration, falling back to def
// when unset or unparseable.
func EnvDurationOr(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// RegisterFlags binds every config field to a flag on flag.CommandLine with
// its env-var fallback; the caller runs flag.Parse afterwards.
func RegisterFlags(cfg *Config) {
	flag.StringVar(&cfg.Listen, "listen", EnvOr("WEBAI_LISTEN", DefaultListen), "address to listen on")
	flag.StringVar(&cfg.Engine, "engine", EnvOr("WEBAI_ENGINE", DefaultEngine), "engine base URL, OpenAI-compatible; /v1 is appended when missing")
	flag.StringVar(&cfg.APIKey, "api-key", EnvOr("WEBAI_API_KEY", ""), "API key for the engine")
	flag.StringVar(&cfg.Cmd, "cmd", EnvOr("WEBAI_CMD", ""), "command backend (e.g. a pi-ask/devin-ask wrapper): JSON request on stdin, markdown on stdout; overrides the engine")
	flag.StringVar(&cfg.SearchURL, "search", EnvOr("WEBAI_SEARCH_URL", DefaultSearchURL), "search API base URL, used by the web_search and web_fetch tools (empty disables web tools)")
	flag.StringVar(&cfg.TTSURL, "tts", EnvOr("WEBAI_TTS_URL", DefaultTTSURL), "kokoro TTS base URL used by read-aloud responses")
	flag.StringVar(&cfg.TTSKey, "tts-key", EnvOr("WEBAI_TTS_KEY", ""), "API key for the kokoro TTS server")
	flag.StringVar(&cfg.STTURL, "stt", EnvOr("WEBAI_STT_URL", DefaultSTTURL), "wyoming STT server host:port used for speech-to-text")
	flag.StringVar(&cfg.YahooURL, "yahoo", EnvOr("WEBAI_YAHOO_URL", DefaultYahooURL), "yahoo finance base URL used by the stock_chart tool and /api/stock")
	flag.StringVar(&cfg.GeocodeURL, "geocode", EnvOr("WEBAI_GEOCODE_URL", DefaultGeocodeURL), "open-meteo geocoding URL used by the weather_forecast tool and /api/weather")
	flag.StringVar(&cfg.OpenMeteoURL, "open-meteo", EnvOr("WEBAI_OPENMETEO_URL", DefaultOpenMeteoURL), "open-meteo forecast URL used by the weather_forecast tool and /api/weather")
	flag.StringVar(&cfg.AirURL, "air", EnvOr("WEBAI_AIR_URL", DefaultAirURL), "open-meteo air quality URL used by the weather widget")
	flag.StringVar(&cfg.SwpcURL, "swpc", EnvOr("WEBAI_SWPC_URL", DefaultSWPCURL), "NOAA space weather product base URL used by the weather widget")
	flag.StringVar(&cfg.ProductShops, "product-shops", EnvOr("WEBAI_PRODUCT_SHOPS", DefaultProductShops), "comma-separated shop domains searched by the product_search tool and /api/product")
	flag.StringVar(&cfg.MealURL, "meal", EnvOr("WEBAI_MEAL_URL", DefaultMealURL), "themealdb API base URL used by the recipe widget")
	flag.StringVar(&cfg.WikiURL, "wiki", EnvOr("WEBAI_WIKI_URL", DefaultWikiURL), "wikipedia REST base URL used by the knowledge-card widget")
	flag.StringVar(&cfg.OpenLibraryURL, "open-library", EnvOr("WEBAI_OPENLIBRARY_URL", DefaultOpenLibraryURL), "open library base URL used by the media widget")
	flag.StringVar(&cfg.TvmazeURL, "tvmaze", EnvOr("WEBAI_TVMAZE_URL", DefaultTvmazeURL), "tvmaze base URL used by the media widget")
	flag.StringVar(&cfg.CoverURL, "cover", EnvOr("WEBAI_COVER_URL", DefaultCoverURL), "open library covers base URL used by the media widget")
	flag.StringVar(&cfg.MementoURL, "memento", EnvOr("MEMENTO_URL", DefaultMementoURL), "memento memory API base URL used by the memory tools; the API key is sent per request by the browser (X-Memento-Key)")
	flag.StringVar(&cfg.PyBoxURL, "pybox", EnvOr("WEBAI_PYBOX_URL", DefaultPyBoxURL), "python sandbox (pybox) base URL used by the run_python tool and the code interpreter; empty disables it")
	flag.DurationVar(&cfg.PyBoxTimeout, "pybox-timeout", EnvDurationOr("WEBAI_PYBOX_TIMEOUT", 120*time.Second), "per-execution timeout for the run_python tool")
}
