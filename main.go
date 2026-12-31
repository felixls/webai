// Command webai serves a chat UI and proxies it to an engine. The engine is
// any OpenAI-compatible server: llama.cpp llama-server, vLLM, Ollama, LM
// Studio, OpenAI, OpenRouter, ...
package main

import (
	"embed"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"os"
)

//go:embed web
var webFS embed.FS

// mux builds the HTTP handler; split out so tests can exercise the routes
// without serving.
func (srv *server) mux(web fs.FS) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	// Serve the PWA manifest with the right content type: Go's mime table
	// does not know .webmanifest, so FileServer would send octet-stream.
	mux.HandleFunc("GET /manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(web, "manifest.webmanifest")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/manifest+json")
		_, _ = w.Write(b)
	})
	mux.Handle("/", http.FileServer(http.FS(web)))
	mux.HandleFunc("GET /api/config", srv.handleConfig)
	mux.HandleFunc("GET /api/models", srv.handleModels)
	mux.HandleFunc("GET /api/caps", srv.handleCaps)
	mux.HandleFunc("POST /api/followups", srv.handleFollowups)
	mux.HandleFunc("POST /api/narrate", srv.handleNarrate)
	mux.HandleFunc("POST /api/chat", srv.handleChat)
	mux.HandleFunc("POST /api/tts", srv.handleTTS)
	mux.HandleFunc("GET /api/tts/voices", srv.handleTTSVoices)
	mux.HandleFunc("POST /api/stt", srv.handleSTT)
	mux.HandleFunc("GET /api/stock", srv.handleStock)
	mux.HandleFunc("GET /api/weather", srv.handleWeather)
	mux.HandleFunc("GET /api/product", srv.handleProduct)
	return mux
}

type config struct {
	listen       string
	engine       string
	apiKey       string
	cmd          string
	searchURL    string
	ttsURL       string
	ttsKey       string
	sttURL       string
	yahooURL     string
	geocodeURL   string
	openMeteoURL string
	airURL       string
	swpcURL      string
	productShops string
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	cfg := config{}
	flag.StringVar(&cfg.listen, "listen", envOr("WEBAI_LISTEN", ":8090"), "address to listen on")
	flag.StringVar(&cfg.engine, "engine", envOr("WEBAI_ENGINE", "http://localhost:8080"), "engine base URL, OpenAI-compatible; /v1 is appended when missing")
	flag.StringVar(&cfg.apiKey, "api-key", envOr("WEBAI_API_KEY", ""), "API key for the engine")
	flag.StringVar(&cfg.cmd, "cmd", envOr("WEBAI_CMD", ""), "command backend (e.g. a pi-ask/devin-ask wrapper): JSON request on stdin, markdown on stdout; overrides the engine")
	flag.StringVar(&cfg.searchURL, "search", envOr("WEBAI_SEARCH_URL", ""), "search API base URL, used by the web_search and web_fetch tools (empty disables web tools)")
	flag.StringVar(&cfg.ttsURL, "tts", envOr("WEBAI_TTS_URL", ""), "kokoro TTS base URL used by read-aloud responses")
	flag.StringVar(&cfg.ttsKey, "tts-key", envOr("WEBAI_TTS_KEY", ""), "API key for the kokoro TTS server")
	flag.StringVar(&cfg.sttURL, "stt", envOr("WEBAI_STT_URL", ""), "wyoming STT server host:port used for speech-to-text")
	flag.StringVar(&cfg.yahooURL, "yahoo", envOr("WEBAI_YAHOO_URL", "https://query1.finance.yahoo.com"), "yahoo finance base URL used by the stock_chart tool and /api/stock")
	flag.StringVar(&cfg.geocodeURL, "geocode", envOr("WEBAI_GEOCODE_URL", "https://geocoding-api.open-meteo.com/v1/search"), "open-meteo geocoding URL used by the weather_forecast tool and /api/weather")
	flag.StringVar(&cfg.openMeteoURL, "open-meteo", envOr("WEBAI_OPENMETEO_URL", "https://api.open-meteo.com/v1/forecast"), "open-meteo forecast URL used by the weather_forecast tool and /api/weather")
	flag.StringVar(&cfg.airURL, "air", envOr("WEBAI_AIR_URL", "https://air-quality-api.open-meteo.com/v1/air-quality"), "open-meteo air quality URL used by the weather widget")
	flag.StringVar(&cfg.swpcURL, "swpc", envOr("WEBAI_SWPC_URL", "https://services.swpc.noaa.gov/products"), "NOAA space weather product base URL used by the weather widget")
	flag.StringVar(&cfg.productShops, "product-shops", envOr("WEBAI_PRODUCT_SHOPS", defaultProductShops), "comma-separated shop domains searched by the product_search tool and /api/product")
	flag.Parse()

	srv := &server{cfg: cfg, client: newHTTPClient()}

	web, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatal(err)
	}
	if cfg.cmd != "" {
		log.Printf("webai listening on %s, command backend %q", cfg.listen, cfg.cmd)
	} else {
		log.Printf("webai listening on %s, engine %s", cfg.listen, cfg.engine)
	}
	log.Fatal(http.ListenAndServe(cfg.listen, srv.mux(web)))
}
