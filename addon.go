package main

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Streamer serves one file of a torrent over HTTP.
type Streamer interface {
	ServePlay(w http.ResponseWriter, r *http.Request, hash string, idx int)
	// Cached reports whether the file that idx/ep selects is already on disk.
	Cached(hash string, idx int, ep string) bool
	// Status lists loaded torrents and those with data on disk.
	Status() []TorrentInfo
	// Delete unloads a torrent and removes its data. It refuses one that is
	// being played.
	Delete(hash string) error
	// Preload downloads a torrent's main file in the background.
	Preload(hash string)
}

type addon struct {
	cfg      Config
	streamer Streamer
	upstream *torrentio
	jackett  *jackett // nil when not configured
	local    *localRoute

	transcoder Transcoder // nil without ffmpeg: the web app then gets direct links
	devices    *devices
	history    *history
	titles     *jackett // looks up names on Cinemeta
	mediaMu    sync.Mutex
	media      map[string]mediaInfo // by source URL
	probing    sync.Map             // sources being probed in the background
	hlsMu      sync.Mutex
	hlsOnce    sync.Once
	runs       map[string]*hlsRun // running encoders by video

	bundleOnce sync.Once
	bundles    map[string][]byte // NuvioTV bundles with our default add-ons
}

var hashRe = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

func NewServer(cfg Config, s Streamer) http.Handler {
	return newAddon(cfg, s, nil).handler()
}

func newAddon(cfg Config, s Streamer, t Transcoder) *addon {
	titles := &jackett{cinemeta: strings.TrimRight(cfg.CinemetaURL, "/"), client: &http.Client{Timeout: 20 * time.Second}, meta: map[string]metaInfo{}}
	return &addon{cfg: cfg, history: newHistory(cfg.DataDir), titles: titles, streamer: s, upstream: newTorrentio(cfg), jackett: newJackett(cfg), local: newLocalRoute(cfg),
		transcoder: t, devices: newDevices(cfg.DataDir), media: map[string]mediaInfo{}, runs: map[string]*hlsRun{}}
}

func (a *addon) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("/{token}/manifest.json", a.gate(a.manifest))
	mux.HandleFunc("/{token}/stream/{type}/{id}", a.gate(a.stream))
	mux.HandleFunc("/{token}/play/{hash}/{idx}/{name...}", a.gate(a.play))
	mux.HandleFunc("/{token}/hls/{hash}/{idx}/{file}", a.gate(a.deviceHLS))
	mux.HandleFunc("/", a.webAuth(a.webApp))
	mux.HandleFunc("POST /login", a.webLogin)
	mux.HandleFunc("GET /status", a.webAuth(a.statusPage))
	mux.HandleFunc("POST /status/delete", a.webAuth(a.statusDelete))
	mux.HandleFunc("POST /status/preload", a.webAuth(a.statusPreload))
	mux.HandleFunc("POST /status/device", a.webAuth(a.statusDevice))
	mux.HandleFunc("POST /status/quality", a.webAuth(a.statusQuality))
	mux.HandleFunc("GET /web/hls/{hash}/{idx}/{file}", a.webAuth(a.webHLS))
	return mux
}

func (a *addon) gate(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.PathValue("token")), []byte(a.cfg.Token)) != 1 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func (a *addon) manifest(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"id":          "dev.local.nuvio-streams",
		"version":     "1.0.0",
		"name":        "Umbrel Streams",
		"description": "Torrentio results streamed over HTTP from your own server.",
		"resources":   []string{"stream"},
		"types":       []string{"movie", "series"},
		"idPrefixes":  []string{"tt"},
		"catalogs":    []any{},
		"behaviorHints": map[string]any{
			"p2p": false,
		},
	})
}

func (a *addon) stream(w http.ResponseWriter, r *http.Request) {
	typ := r.PathValue("type")
	id := strings.TrimSuffix(r.PathValue("id"), ".json")
	// Links differ for the web page and the apps, and local copies change.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Sec-Fetch-Site, Authorization")
	streams := []Stream{}
	if (typ == "movie" || typ == "series") && strings.HasPrefix(id, "tt") {
		streams = a.streams(r, typ, id)
	}
	writeJSON(w, map[string]any{"streams": streams})
}

func (a *addon) play(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if !hashRe.MatchString(hash) || err != nil {
		http.Error(w, "bad torrent reference", http.StatusBadRequest)
		return
	}
	hash = strings.ToLower(hash)
	if isInternal(r) {
		a.streamer.ServePlay(w, r, hash, idx)
		return
	}
	u, route := a.local.redirect(r)
	a.local.logRoute(r, hash, idx, route)
	if u != "" {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, u, http.StatusFound)
		return
	}
	if w = a.adapt(w, r, hash, idx); w != nil {
		if r.Method == http.MethodGet {
			w = a.watchOriginal(w, r, hash, idx)
		}
		a.streamer.ServePlay(w, r, hash, idx)
	}
}

// baseURL is the public origin Nuvio used to reach us, so generated links
// work unchanged on LAN, Tailscale or behind a reverse proxy.
func baseURL(cfg Config, r *http.Request) string {
	if cfg.BaseURL != "" {
		return strings.TrimRight(cfg.BaseURL, "/")
	}
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	if p := firstValue(r.Header.Get("X-Forwarded-Proto")); p == "http" || p == "https" {
		proto = p
	}
	host := r.Host
	if h := firstValue(r.Header.Get("X-Forwarded-Host")); h != "" {
		host = h
	}
	return proto + "://" + host
}

func firstValue(h string) string {
	if i := strings.IndexByte(h, ','); i >= 0 {
		h = h[:i]
	}
	return strings.TrimSpace(h)
}
