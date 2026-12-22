package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// loginCookie remembers a browser that typed WEB_PASSWORD on the login page.
// Its value is derived from the token and the password, so it cannot be
// guessed and stops working when the password changes.
const loginCookie = "nuvio_login"

func (a *addon) loginToken() string {
	m := hmac.New(sha256.New, []byte(a.cfg.Token))
	m.Write([]byte("web-login:" + a.cfg.WebPassword))
	return hex.EncodeToString(m.Sum(nil))
}

// loggedIn: the login cookie, or HTTP Basic auth (any user name, the
// WEB_PASSWORD password) for scripts.
func (a *addon) loggedIn(r *http.Request) bool {
	if c, err := r.Cookie(loginCookie); err == nil &&
		subtle.ConstantTimeCompare([]byte(c.Value), []byte(a.loginToken())) == 1 {
		return true
	}
	_, pass, ok := r.BasicAuth()
	return ok && subtle.ConstantTimeCompare([]byte(pass), []byte(a.cfg.WebPassword)) == 1
}

// webAuth guards the web app. Pages ask for the password with an HTML form,
// since TV browsers often cannot show a Basic auth prompt; other requests
// just get 401. Without WEB_PASSWORD the page does not exist.
func (a *addon) webAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.cfg.WebPassword == "" {
			http.NotFound(w, r)
			return
		}
		if a.loggedIn(r) {
			next(w, r)
			return
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			(r.URL.Path == "/" || strings.Contains(r.Header.Get("Accept"), "text/html")) {
			loginPage(w, r.URL.RequestURI(), false)
			return
		}
		http.Error(w, "log in first", http.StatusUnauthorized)
	}
}

// webLogin checks the password from the login form and remembers the
// browser for good.
func (a *addon) webLogin(w http.ResponseWriter, r *http.Request) {
	if a.cfg.WebPassword == "" {
		http.NotFound(w, r)
		return
	}
	next := r.PostFormValue("next")
	if subtle.ConstantTimeCompare([]byte(r.PostFormValue("password")), []byte(a.cfg.WebPassword)) != 1 {
		time.Sleep(500 * time.Millisecond) // slow down guessing
		loginPage(w, next, true)
		return
	}
	const forever = 20 * 365 * 24 * time.Hour
	http.SetCookie(w, &http.Cookie{
		Name: loginCookie, Value: a.loginToken(), Path: "/",
		MaxAge: int(forever.Seconds()), Expires: time.Now().Add(forever), // old TV browsers read only Expires
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
	// only paths on this site, never another host
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		next = "/"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func loginPage(w http.ResponseWriter, next string, wrong bool) {
	msg := ""
	if wrong {
		msg = `<p class="err">Wrong password</p>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	fmt.Fprintf(w, `<!DOCTYPE html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Umbrel Streams</title>
<style>
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:#0d0d0d;color:#eee;font:24px sans-serif}
form{width:80%%;max-width:560px;text-align:center}
h1{font-size:40px;margin:0 0 32px}
input{display:block;box-sizing:border-box;width:100%%;font-size:32px;padding:20px;margin:0 0 24px;border-radius:12px;border:3px solid #444;background:#1c1c1c;color:#fff}
input:focus,button:focus{outline:none;border-color:#fff}
button{width:100%%;font-size:32px;padding:20px;border-radius:12px;border:3px solid transparent;background:#fff;color:#000}
.err{color:#ff6b81}
</style></head>
<body><form method="post" action="/login">
<h1>Umbrel Streams</h1>%s
<input type="password" name="password" placeholder="Password" autofocus autocomplete="current-password">
<input type="hidden" name="next" value="%s">
<button type="submit">Log in</button>
</form></body></html>
`, msg, html.EscapeString(next))
}

// platformDetect picks NuvioTV's platform from what the page can really use.
// The TV build forces "tizen", and the app's own fallback trusts the user
// agent, which a TV's web browser shares with installed apps although it has
// none of their media APIs (Samsung AVPlay, LG's webOS services).
const platformDetect = `(window.tizen || (window.webapis && window.webapis.avplay)) ? "tizen"` +
	` : (window.PalmSystem || window.webOSSystem) ? "webos" : "browser"`

// webPatches adapt the NuvioTV TV build to this hosted page: old, new text.
var webPatches = map[string][][2]string{
	"/main.js": {
		{`__NUVIO_PLATFORM__ = "tizen"`, `__NUVIO_PLATFORM__ = ` + platformDetect},
		// background services ship only inside the installed TV app
		{`__NUVIO_TIZEN_ENGINEFS_SERVICE_ENABLED__ = true`, `__NUVIO_TIZEN_ENGINEFS_SERVICE_ENABLED__ = false`},
		{`__NUVIO_TIZEN_PLUGIN_SERVICE_ENABLED__ = true`, `__NUVIO_TIZEN_PLUGIN_SERVICE_ENABLED__ = false`},
	},
	// A browser gets 18 s to show the first frame (a TV 45 s). Starting a
	// transcode inside a part of a torrent not downloaded yet can take longer.
	"/chunks/player.js": {{`:45e3:18e3:`, `:45e3:6e4:`}},
}

// defaultAddons is NuvioTV's built-in add-on list (base URLs), used by a
// browser profile that has not saved its own list yet.
const defaultAddons = `"https://v3-cinemeta.strem.io","https://opensubtitles-v3.strem.io"]`

// patchedBundle returns a NuvioTV bundle whose default add-on list also holds
// this add-on (on whatever origin the page was opened from) and WEB_ADDONS.
func (a *addon) patchedBundle(name string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(a.cfg.WebDir, name))
	if err != nil {
		return nil, err
	}
	extra := []string{`location.origin+` + strconv.Quote("/"+a.cfg.Token)}
	for i := range a.webAddonBases() {
		extra = append(extra, `location.origin+`+strconv.Quote("/ext/"+strconv.Itoa(i)))
	}
	repl := strings.TrimSuffix(defaultAddons, "]") + "," + strings.Join(extra, ",") + "]"
	if !bytes.Contains(b, []byte(defaultAddons)) {
		log.Printf("web: default add-on list not found in %s; add-ons must be added by hand", name)
		return b, nil
	}
	return bytes.Replace(b, []byte(defaultAddons), []byte(repl), 1), nil
}

// webApp serves the NuvioTV web app unpacked in WEB_DIR.
func (a *addon) webApp(w http.ResponseWriter, r *http.Request) {
	// /ext/<n>/... can't be a mux pattern: it would clash with /{token}/play/...
	if strings.HasPrefix(r.URL.Path, "/ext/") {
		a.webExt(w, r)
		return
	}
	if a.cfg.WebDir == "" {
		http.NotFound(w, r)
		return
	}
	// Samsung's TV API script only exists on the TV; give browsers an empty one.
	if r.URL.Path == "/$WEBAPIS/webapis/webapis.js" {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		return
	}
	if fix, ok := webPatches[r.URL.Path]; ok {
		b, err := os.ReadFile(filepath.Join(a.cfg.WebDir, filepath.FromSlash(r.URL.Path)))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		for _, f := range fix {
			if !bytes.Contains(b, []byte(f[0])) {
				log.Printf("web: %q not found in %s", f[0], r.URL.Path)
			}
			b = bytes.Replace(b, []byte(f[0]), []byte(f[1]), 1)
		}
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(b)
		return
	}
	if r.URL.Path == "/app.bundle.js" || r.URL.Path == "/app.bundle.legacy.js" {
		a.bundleOnce.Do(func() {
			a.bundles = map[string][]byte{}
			for _, n := range []string{"app.bundle.js", "app.bundle.legacy.js"} {
				if b, err := a.patchedBundle(n); err == nil {
					a.bundles["/"+n] = b
				}
			}
		})
		if b, ok := a.bundles[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeContent(w, r, r.URL.Path, time.Time{}, bytes.NewReader(b))
			return
		}
	}
	if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.FileServer(http.Dir(a.cfg.WebDir)).ServeHTTP(w, r)
}

// isWebClient reports a request from the hosted web app: it carries the web
// password or comes from our own page, and ffmpeg is there to transcode for it.
func (a *addon) isWebClient(r *http.Request) bool {
	if a.cfg.WebPassword == "" || a.transcoder == nil {
		return false
	}
	// The page fetches add-on URLs without credentials, but browsers mark
	// requests from our own page; Nuvio's native apps send no such header.
	if r.Header.Get("Sec-Fetch-Site") == "same-origin" {
		return true
	}
	return a.loggedIn(r)
}

// webAddonBases lists the WEB_ADDONS base URLs (without /manifest.json).
func (a *addon) webAddonBases() []string {
	var out []string
	for _, u := range strings.Split(a.cfg.WebAddons, ",") {
		if u = strings.TrimSuffix(strings.TrimSpace(u), "/manifest.json"); u != "" {
			out = append(out, u)
		}
	}
	return out
}

// webExt proxies the n-th WEB_ADDONS add-on on our own origin: in a browser
// NuvioTV sends headers (x-user-agent) other add-ons' CORS rules refuse.
func (a *addon) webExt(w http.ResponseWriter, r *http.Request) {
	bases := a.webAddonBases()
	ns, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/ext/"), "/")
	n, err := strconv.Atoi(ns)
	if err != nil || n < 0 || n >= len(bases) || r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	rest = "/" + rest
	target, err := url.Parse(bases[n] + rest)
	if err != nil {
		http.Error(w, "bad add-on URL", http.StatusBadGateway)
		return
	}
	target.RawQuery = r.URL.RawQuery
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = target
			pr.Out.Host = target.Host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
		},
	}
	proxy.ServeHTTP(w, r)
}
