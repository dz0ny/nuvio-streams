package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Port, Token, DataDir, BaseURL, TorrentioURL, TorrentioOpts string
	JackettURL, JackettKey, CinemetaURL                        string
	WebPassword                                                string
	WebDir, WebAddons                                          string
	AddonURLs                                                  string // origins the status page offers the add-on at
	CacheBytes, HLSCacheBytes                                  int64
	Idle                                                       time.Duration
	TorrentPort                                                int
	UploadBytes                                                int // per second to peers; 0 = unlimited
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) (int, error) {
	v := env(key, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s: %q is not a non-negative integer", key, v)
	}
	return n, nil
}

func LoadConfig() (Config, error) {
	c := Config{
		Port:          env("PORT", "8787"),
		Token:         env("TOKEN", ""),
		DataDir:       env("DATA_DIR", "./data"),
		BaseURL:       env("BASE_URL", ""),
		TorrentioURL:  strings.TrimRight(env("TORRENTIO_URL", "https://torrentio.strem.fun"), "/"),
		TorrentioOpts: env("TORRENTIO_OPTS", "qualityfilter=threed,cam"),
		JackettURL:    env("JACKETT_URL", ""),
		JackettKey:    env("JACKETT_API_KEY", ""),
		CinemetaURL:   env("CINEMETA_URL", "https://v3-cinemeta.strem.io"),
		// The web page at / is off unless WEB_PASSWORD is set.
		WebPassword: env("WEB_PASSWORD", ""),
		// WEB_DIR holds the unpacked NuvioTV web app served at /.
		WebDir: env("WEB_DIR", ""),
		// WEB_ADDONS: comma-separated manifest URLs the web app starts with.
		WebAddons: env("WEB_ADDONS", ""),
		// ADDON_URLS: comma-separated origins (LAN, tunnel) the status page
		// lists the add-on's manifest at; default the page's own address.
		AddonURLs: env("ADDON_URLS", ""),
	}
	gb, err := envInt("CACHE_GB", 50)
	if err != nil {
		return c, err
	}
	hlsGB, err := envInt("HLS_CACHE_GB", 20)
	if err != nil {
		return c, err
	}
	c.HLSCacheBytes = int64(hlsGB) << 30
	idle, err := envInt("IDLE_MINUTES", 10)
	if err != nil {
		return c, err
	}
	// Uploading to peers shares the home upload link with the Cloudflare
	// tunnel the streams go out through.
	up, err := envInt("UPLOAD_KBPS", 256)
	if err != nil {
		return c, err
	}
	c.UploadBytes = up << 10
	if c.TorrentPort, err = envInt("TORRENT_PORT", 42069); err != nil {
		return c, err
	}
	c.CacheBytes = int64(gb) << 30
	c.Idle = time.Duration(idle) * time.Minute
	if err := os.MkdirAll(c.DataDir, 0o755); err != nil {
		return c, err
	}
	if c.Token == "" {
		if c.Token, err = loadOrCreateToken(filepath.Join(c.DataDir, "token")); err != nil {
			return c, err
		}
	}
	if strings.ContainsAny(c.Token, "/?#% ") {
		return c, fmt.Errorf("TOKEN must not contain / ? # %% or spaces")
	}
	return c, nil
}

func loadOrCreateToken(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t, nil
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	t := hex.EncodeToString(buf)
	return t, os.WriteFile(path, []byte(t+"\n"), 0o600)
}
