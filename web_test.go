package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func webCfg() Config {
	c := testCfg()
	c.WebPassword = "pw"
	return c
}

func webDirCfg(t *testing.T) Config {
	c := webCfg()
	c.WebDir = t.TempDir()
	os.WriteFile(filepath.Join(c.WebDir, "index.html"), []byte("<title>Nuvio TV</title>"), 0o644)
	os.MkdirAll(filepath.Join(c.WebDir, "js"), 0o755)
	os.WriteFile(filepath.Join(c.WebDir, "js", "app.js"), []byte("console.log(1)"), 0o644)
	return c
}

func TestWebServesApp(t *testing.T) {
	h := NewServer(webDirCfg(t), nopStreamer{})
	for _, p := range []string{"/", "/js/app.js"} {
		if w := authGet(h, p, ""); w.Code != 401 {
			t.Errorf("%s without password = %d, want 401", p, w.Code)
		}
	}
	if w := authGet(h, "/", "pw"); w.Code != 200 || !strings.Contains(w.Body.String(), "Nuvio TV") {
		t.Errorf("GET / = %d %q", w.Code, w.Body.String())
	}
	if w := authGet(h, "/js/app.js", "pw"); w.Code != 200 || w.Body.String() != "console.log(1)" {
		t.Errorf("GET /js/app.js = %d %q", w.Code, w.Body.String())
	}
	if w := authGet(h, "/$WEBAPIS/webapis/webapis.js", "pw"); w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") {
		t.Errorf("webapis stub = %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if w := authGet(h, "/nope.js", "pw"); w.Code != 404 {
		t.Errorf("missing file = %d, want 404", w.Code)
	}
	if w := authGet(h, "/tok/manifest.json", ""); w.Code != 200 {
		t.Errorf("manifest must stay open, got %d", w.Code)
	}
}

func authGet(h http.Handler, path, pass string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	if pass != "" {
		r.SetBasicAuth("me", pass)
	}
	r.RemoteAddr = "192.168.1.9:1"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestWebDisabledWithoutPassword(t *testing.T) {
	if w := authGet(NewServer(testCfg(), nopStreamer{}), "/", ""); w.Code != 404 {
		t.Errorf("GET / without WEB_PASSWORD = %d, want 404", w.Code)
	}
}

func TestWebNeedsPassword(t *testing.T) {
	h := NewServer(webDirCfg(t), nopStreamer{})
	for _, p := range []string{"", "wrong"} {
		w := authGet(h, "/", p)
		// an HTML form, not a browser password prompt TVs cannot show
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "" || !strings.Contains(w.Body.String(), `type="password"`) {
			t.Errorf("password %q: code %d, WWW-Authenticate %q", p, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
	// the add-on itself stays open for Nuvio
	if w := authGet(h, "/tok/manifest.json", ""); w.Code != 200 {
		t.Errorf("manifest needs no password, got %d", w.Code)
	}
}

func TestWebDefaultAddons(t *testing.T) {
	cfg := webDirCfg(t)
	cfg.WebAddons = "https://subsense.nepiraw.com/abcd1234-%7B%22languages%22%3A%5B%22en%22%5D%7D/manifest.json"
	for _, f := range []string{"app.bundle.js", "app.bundle.legacy.js"} {
		os.WriteFile(filepath.Join(cfg.WebDir, f), []byte("var x;"+defaultsLiteral+";"), 0o644)
	}
	h := NewServer(cfg, nopStreamer{})
	want := `mDe=["https://v3-cinemeta.strem.io","https://opensubtitles-v3.strem.io",location.origin+"/tok",location.origin+"/ext/0"],aee=1`
	for _, f := range []string{"/app.bundle.js", "/app.bundle.legacy.js"} {
		w := authGet(h, f, "pw")
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s = %d %q", f, w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") && !strings.HasPrefix(ct, "application/javascript") {
			t.Errorf("%s content type %q", f, ct)
		}
	}
	if w := authGet(h, "/app.bundle.js", ""); w.Code != 401 {
		t.Errorf("bundle without password = %d", w.Code)
	}
}

func TestWebAddonProxy(t *testing.T) {
	var got *http.Request
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"sub"}`)
	}))
	defer up.Close()
	cfg := webCfg()
	cfg.WebAddons = up.URL + "/kq-%7B%22l%22%3A%5B%22en%22%5D%7D/manifest.json"
	h := NewServer(cfg, nopStreamer{})
	if w := authGet(h, "/ext/0/manifest.json", ""); w.Code != 401 {
		t.Errorf("proxy without password = %d", w.Code)
	}
	r := httptest.NewRequest("GET", "/ext/0/subtitles/movie/tt1.json?x=1", nil)
	r.SetBasicAuth("u", "pw")
	r.Header.Set("X-User-Agent", "NuvioTV")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != `{"id":"sub"}` {
		t.Fatalf("proxy = %d %q", w.Code, w.Body.String())
	}
	if got.RequestURI != "/kq-%7B%22l%22%3A%5B%22en%22%5D%7D/subtitles/movie/tt1.json?x=1" {
		t.Errorf("upstream got %q", got.RequestURI)
	}
	if got.Header.Get("Authorization") != "" {
		t.Error("web password leaked upstream")
	}
	if w := authGet(h, "/ext/1/manifest.json", "pw"); w.Code != 404 {
		t.Errorf("unknown add-on = %d", w.Code)
	}
}

const defaultsLiteral = `mDe=["https://v3-cinemeta.strem.io","https://opensubtitles-v3.strem.io"],aee=1`

func postLogin(h http.Handler, form string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/login", strings.NewReader(form))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func cookieGet(h http.Handler, path string, c *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	if c != nil {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestWebLoginPage(t *testing.T) {
	h := NewServer(webDirCfg(t), nopStreamer{})
	w := cookieGet(h, "/", nil)
	body := w.Body.String()
	for _, s := range []string{"<form", `method="post"`, `action="/login"`, `name="password"`, `type="password"`} {
		if !strings.Contains(body, s) {
			t.Errorf("login page misses %s:\n%s", s, body)
		}
	}
	if w.Header().Get("WWW-Authenticate") != "" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Errorf("headers = %v", w.Header())
	}
	// other files get no page and no browser prompt either
	if w := cookieGet(h, "/js/app.js", nil); w.Code != 401 || w.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("asset without login = %d %v", w.Code, w.Header())
	}
}

func TestWebLoginRemembersForever(t *testing.T) {
	h := NewServer(webDirCfg(t), nopStreamer{})
	if w := postLogin(h, "password=wrong"); len(w.Result().Cookies()) != 0 || !strings.Contains(w.Body.String(), "Wrong password") {
		t.Errorf("wrong password = %d cookies %v", w.Code, w.Result().Cookies())
	}
	w := postLogin(h, "password=pw")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("login = %d, Location %q", w.Code, w.Header().Get("Location"))
	}
	cs := w.Result().Cookies()
	if len(cs) != 1 || !cs[0].HttpOnly || cs[0].MaxAge < 10*365*24*3600 || cs[0].Expires.Before(time.Now().AddDate(10, 0, 0)) {
		t.Fatalf("cookie = %+v", cs)
	}
	if strings.Contains(cs[0].Value, "pw") {
		t.Error("the cookie must not carry the password")
	}
	if w := cookieGet(h, "/", cs[0]); w.Code != 200 || !strings.Contains(w.Body.String(), "Nuvio TV") {
		t.Errorf("GET / with cookie = %d %q", w.Code, w.Body.String())
	}
	if w := cookieGet(h, "/js/app.js", cs[0]); w.Code != 200 {
		t.Errorf("asset with cookie = %d", w.Code)
	}
	// a cookie made for another password does not open the page
	bad := *cs[0]
	bad.Value = "0" + bad.Value[1:]
	if w := cookieGet(h, "/", &bad); w.Code != 401 {
		t.Errorf("forged cookie = %d", w.Code)
	}
}

func TestWebLoginRedirectsBack(t *testing.T) {
	h := NewServer(webDirCfg(t), nopStreamer{})
	for next, want := range map[string]string{"/web/x?y=1": "/web/x?y=1", "//evil.com": "/", "https://evil.com": "/", "": "/"} {
		w := postLogin(h, "password=pw&next="+url.QueryEscape(next))
		if loc := w.Header().Get("Location"); loc != want {
			t.Errorf("next %q: Location %q, want %q", next, loc, want)
		}
	}
}

func TestWebClientWithLoginCookieGetsHLS(t *testing.T) {
	cfg := webCfg()
	a := newAddon(cfg, nopStreamer{}, &fakeTranscoder{dur: 1})
	c := &http.Cookie{Name: loginCookie, Value: a.loginToken()}
	r := httptest.NewRequest("GET", "/tok/stream/movie/tt1.json", nil)
	r.AddCookie(c)
	if !a.isWebClient(r) {
		t.Error("a logged-in browser must get transcoded links")
	}
}

type statusStreamer struct {
	nopStreamer
	list      []TorrentInfo
	deleted   []string
	preloaded []string
	err       error
}

func (s *statusStreamer) Status() []TorrentInfo { return s.list }
func (s *statusStreamer) Preload(hash string)   { s.preloaded = append(s.preloaded, hash) }

func (s *statusStreamer) Delete(hash string) error {
	s.deleted = append(s.deleted, hash)
	return s.err
}

func TestStatusPage(t *testing.T) {
	cfg := webCfg()
	cfg.DataDir = t.TempDir()
	st := &statusStreamer{list: []TorrentInfo{
		{Hash: hashA, Name: "Playing.Now.1080p", Active: true, Readers: 1, Size: 2 << 30, Done: 1 << 30, OnDisk: 1 << 30, Peers: 12, Speed: 5 << 20},
		{Hash: hashC, Name: "Old.Movie.2160p", Size: 10 << 30, Done: 10 << 30, OnDisk: 10 << 30, Used: time.Now().Add(-48 * time.Hour)},
	}}
	h := newAddon(cfg, st, nil).handler()
	if w := cookieGet(h, "/status", nil); w.Code != 401 || strings.Contains(w.Body.String(), "Old.Movie") {
		t.Fatalf("status without login = %d", w.Code)
	}
	w := authGet(h, "/status", "pw")
	body := w.Body.String()
	for _, s := range []string{"Playing.Now.1080p", "Old.Movie.2160p", "50%", "100%", "12 peers", "5.0 MB/s",
		`action="/status/delete"`, `value="` + hashC + `"`, `action="/status/preload"`} {
		if !strings.Contains(body, s) {
			t.Errorf("status page misses %q", s)
		}
	}
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Errorf("status = %d %q", w.Code, w.Header().Get("Content-Type"))
	}
}

func TestStatusDelete(t *testing.T) {
	cfg := webCfg()
	cfg.DataDir = t.TempDir()
	st := &statusStreamer{}
	a := newAddon(cfg, st, nil)
	h := a.handler()
	segs := a.hlsDir(hashC, 0, "", qualities[0])
	os.MkdirAll(segs, 0o755)
	os.WriteFile(filepath.Join(segs, "0.ts"), []byte("x"), 0o644)
	other := a.hlsDir(hashA, 0, "", qualities[0])
	os.MkdirAll(other, 0o755)

	del := func(form, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/status/delete", strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.SetBasicAuth("me", "pw")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := del("hash="+hashC, "https://evil.example"); w.Code != 403 || len(st.deleted) != 0 {
		t.Errorf("cross-site delete = %d, deleted %v", w.Code, st.deleted)
	}
	if w := del("hash=nothex", ""); w.Code != 400 {
		t.Errorf("bad hash = %d", w.Code)
	}
	w := del("hash="+strings.ToUpper(hashC), "http://example.com")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/status" || strings.Join(st.deleted, ",") != hashC {
		t.Errorf("delete = %d %q, deleted %v", w.Code, w.Header().Get("Location"), st.deleted)
	}
	if _, err := os.Stat(segs); !os.IsNotExist(err) {
		t.Error("transcoded segments of the deleted torrent must go too")
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("other torrents' segments must stay")
	}
	st.err = errors.New("playing right now")
	if w := del("hash="+hashA, ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "playing right now") {
		t.Errorf("delete in use = %d %q", w.Code, w.Body.String())
	}
}

func TestStatusPreload(t *testing.T) {
	cfg := webCfg()
	cfg.DataDir = t.TempDir()
	st := &statusStreamer{list: []TorrentInfo{
		{Hash: hashA, Name: "Half", Size: 100, Done: 40},
		{Hash: hashC, Name: "Whole", Size: 100, Done: 100},
		{Hash: hashB, Name: "Going", Active: true, Preloading: true, Size: 100, Done: 50},
	}}
	h := newAddon(cfg, st, nil).handler()
	body := authGet(h, "/status", "pw").Body.String()
	// only an incomplete torrent that is not already preloading offers it
	if n := strings.Count(body, `action="/status/preload"`); n != 1 {
		t.Errorf("%d preload buttons, want 1", n)
	}
	if !strings.Contains(body, "Preloading") {
		t.Error("a preloading torrent must say so")
	}
	r := httptest.NewRequest("POST", "/status/preload", strings.NewReader("hash="+hashA))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://evil.example")
	r.SetBasicAuth("me", "pw")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 || len(st.preloaded) != 0 {
		t.Errorf("cross-site preload = %d", w.Code)
	}
	r = httptest.NewRequest("POST", "/status/preload", strings.NewReader("hash="+hashA))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetBasicAuth("me", "pw")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || strings.Join(st.preloaded, ",") != hashA {
		t.Errorf("preload = %d, preloaded %v", w.Code, st.preloaded)
	}
}

func TestStatusShowsManifests(t *testing.T) {
	cfg := webCfg()
	cfg.DataDir = t.TempDir()
	cfg.AddonURLs = "http://192.168.1.5:8787, https://tv.example.com/"
	h := newAddon(cfg, &statusStreamer{}, nil).handler()
	body := authGet(h, "/status", "pw").Body.String()
	for _, s := range []string{
		`http://192.168.1.5:8787/tok/manifest.json`,
		`https://tv.example.com/tok/manifest.json`,
		// Nuvio opens stremio:// install links as https
		`href="stremio://tv.example.com/tok/manifest.json"`,
	} {
		if !strings.Contains(body, s) {
			t.Errorf("status page misses %q", s)
		}
	}
	if strings.Contains(body, `stremio://192.168.1.5`) {
		t.Error("an http add-on cannot be installed through stremio://, which Nuvio opens as https")
	}

	cfg.AddonURLs = "" // defaults to the address the page was opened on
	h = newAddon(cfg, &statusStreamer{}, nil).handler()
	if body := authGet(h, "/status", "pw").Body.String(); !strings.Contains(body, `http://example.com/tok/manifest.json`) {
		t.Error("without ADDON_URLS the page's own address is shown")
	}
}
