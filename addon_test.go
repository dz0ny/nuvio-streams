package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

type nopStreamer struct{}

func (nopStreamer) ServePlay(w http.ResponseWriter, r *http.Request, hash string, idx int) {
	w.WriteHeader(204)
}

func (nopStreamer) Cached(hash string, idx int, ep string) bool { return false }

func (nopStreamer) Status() []TorrentInfo { return nil }

func (nopStreamer) Delete(hash string) error { return nil }

func (nopStreamer) Preload(hash string) {}

func testCfg() Config {
	return Config{Token: "tok", TorrentioOpts: "sort=seeders|qualityfilter=scr,cam"}
}

func get(h http.Handler, path string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestManifest(t *testing.T) {
	w := get(NewServer(testCfg(), nopStreamer{}), "/tok/manifest.json", nil)
	if w.Code != 200 {
		t.Fatalf("code %d", w.Code)
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("missing CORS header")
	}
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"id":         "dev.local.nuvio-streams",
		"resources":  []any{"stream"},
		"types":      []any{"movie", "series"},
		"idPrefixes": []any{"tt"},
		"catalogs":   []any{},
	}
	for k, v := range want {
		if !reflect.DeepEqual(m[k], v) {
			t.Errorf("%s = %v, want %v", k, m[k], v)
		}
	}
	if m["name"] == nil || m["version"] == nil {
		t.Error("name/version required")
	}
}

func TestTokenGate(t *testing.T) {
	h := NewServer(testCfg(), nopStreamer{})
	for _, p := range []string{"/bad/manifest.json", "/manifest.json", "/bad/stream/movie/tt1.json", "/bad/play/aa/0/x"} {
		if c := get(h, p, nil).Code; c != 404 {
			t.Errorf("%s: code %d, want 404", p, c)
		}
	}
	if c := get(h, "/healthz", nil).Code; c != 200 {
		t.Errorf("healthz %d", c)
	}
}

func TestBaseURL(t *testing.T) {
	r := httptest.NewRequest("GET", "http://10.0.0.5:8787/x", nil)
	if got := baseURL(Config{}, r); got != "http://10.0.0.5:8787" {
		t.Errorf("plain: %s", got)
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set("X-Forwarded-Host", "a.example")
	if got := baseURL(Config{}, r); got != "https://a.example" {
		t.Errorf("forwarded: %s", got)
	}
	if got := baseURL(Config{BaseURL: "https://b.example/"}, r); got != "https://b.example" {
		t.Errorf("override: %s", got)
	}
}
