package main

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const testLAN = "http://192.168.1.10:8797"

func localAddon(t *testing.T) (*addon, http.Handler, *time.Time) {
	t.Helper()
	a := newAddon(Config{Token: "tok", LocalURL: testLAN}, okStreamer{}, nil)
	now := time.Unix(1000, 0)
	a.local.now = func() time.Time { return now }
	a.local.setHome([]netip.Prefix{netip.MustParsePrefix("203.0.113.7/32"), netip.MustParsePrefix("2001:db8:1:2::/64")})
	return a, a.handler(), &now
}

const playPath = "/tok/play/0123456789012345678901234567890123456789/-1/video"

func relayPlay(h http.Handler, target, client string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", target, nil)
	if client != "" {
		r.Header.Set("Cf-Connecting-Ip", client)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestHomeClientIsSentToLAN(t *testing.T) {
	for _, ip := range []string{"203.0.113.7", "2001:db8:1:2:aaaa::1"} {
		_, h, _ := localAddon(t)
		w := relayPlay(h, playPath+"?ep=S01E02", ip)
		if w.Code != http.StatusFound {
			t.Fatalf("%s: status %d, want 302", ip, w.Code)
		}
		u, err := url.Parse(w.Header().Get("Location"))
		if err != nil || u.Scheme+"://"+u.Host != testLAN || u.Path != playPath || u.Query().Get("ep") != "S01E02" {
			t.Errorf("%s: Location %q", ip, w.Header().Get("Location"))
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: redirect may be cached", ip)
		}
	}
}

func TestOthersAreServedDirectly(t *testing.T) {
	_, h, _ := localAddon(t)
	for _, ip := range []string{"", "198.51.100.1", "2001:db8:1:3::1", "junk"} {
		if w := relayPlay(h, playPath, ip); w.Code != http.StatusOK {
			t.Errorf("client %q: status %d, want 200", ip, w.Code)
		}
	}
	off := NewServer(Config{Token: "tok"}, okStreamer{})
	if w := relayPlay(off, playPath, "203.0.113.7"); w.Code != http.StatusOK {
		t.Errorf("without LOCAL_URL: status %d, want 200", w.Code)
	}
}

func TestRelayServesWhenLANIsNotReached(t *testing.T) {
	_, h, now := localAddon(t)
	relayPlay(h, playPath, "203.0.113.7")
	*now = now.Add(localWait)
	if w := relayPlay(h, playPath, "203.0.113.7"); w.Code != http.StatusOK {
		t.Fatalf("retry: status %d, want 200 over the relay", w.Code)
	}
	*now = now.Add(localRetry - time.Second)
	if w := relayPlay(h, playPath, "203.0.113.7"); w.Code != http.StatusOK {
		t.Errorf("while LAN is marked down: status %d, want 200", w.Code)
	}
	*now = now.Add(2 * time.Second)
	if w := relayPlay(h, playPath, "203.0.113.7"); w.Code != http.StatusFound {
		t.Errorf("later: status %d, want another try at LAN", w.Code)
	}
}

func TestQuickRetriesFallBackToRelay(t *testing.T) {
	_, h, _ := localAddon(t)
	for i := 0; i < localTries; i++ {
		relayPlay(h, playPath, "203.0.113.7")
	}
	if w := relayPlay(h, playPath, "203.0.113.7"); w.Code != http.StatusOK {
		t.Errorf("status %d, want 200 over the relay", w.Code)
	}
}

func TestLANStaysInUseOnceReached(t *testing.T) {
	_, h, now := localAddon(t)
	for i := 0; i < 5; i++ {
		w := relayPlay(h, playPath, "203.0.113.7")
		if w.Code != http.StatusFound {
			t.Fatalf("request %d: status %d, want 302", i, w.Code)
		}
		u, _ := url.Parse(w.Header().Get("Location"))
		// The marked link is served even if a proxy adds the header again.
		if w := relayPlay(h, u.RequestURI(), "203.0.113.7"); w.Code != http.StatusOK {
			t.Fatalf("LAN request %d: status %d, want 200", i, w.Code)
		}
		*now = now.Add(time.Minute)
	}
}

func TestPlayRouteIsLogged(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	_, h, now := localAddon(t)
	check := func(step, want string) {
		t.Helper()
		got := buf.String()
		buf.Reset()
		if want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s: logged %q, want %q", step, got, want)
		}
	}
	const home, away = "203.0.113.7", "198.51.100.1"
	marked := playPath + "?" + localMark + "=" + home
	relayPlay(h, playPath, home)
	check("home", routeSent)
	relayPlay(h, marked, "")
	check("arrived", routeLocal)
	relayPlay(h, playPath, home)
	relayPlay(h, marked, "")
	check("more ranges", "")
	relayPlay(h, playPath, away)
	check("away", routeAway)
	relayPlay(h, playPath, "")
	check("direct", routeDirect)
	*now = now.Add(routeQuiet)
	relayPlay(h, marked, "")
	check("after a pause", routeLocal)
	relayPlay(h, playPath, home)
	*now = now.Add(localWait)
	buf.Reset()
	relayPlay(h, playPath, home)
	check("not reached", routeNoReach)

	off := NewServer(Config{Token: "tok"}, okStreamer{})
	relayPlay(off, playPath, home)
	check("off", routeOff)
}

func TestParseTrace(t *testing.T) {
	for in, want := range map[string]string{
		"fl=1\nip=203.0.113.7\nts=2\n":    "203.0.113.7/32",
		"fl=1\nip=2001:db8:1:2:3:4:5:6\n": "2001:db8:1:2::/64",
	} {
		if p, ok := parseTrace(in); !ok || p.String() != want {
			t.Errorf("parseTrace(%q) = %v %v, want %s", in, p, ok, want)
		}
	}
	if _, ok := parseTrace("<html>"); ok {
		t.Error("parsed junk")
	}
}

type okStreamer struct{ nopStreamer }

func (okStreamer) ServePlay(w http.ResponseWriter, r *http.Request, hash string, idx int) {
	w.WriteHeader(http.StatusOK)
}

func TestClientIP(t *testing.T) {
	for _, c := range []struct{ query, cf, xff, want string }{
		{"", "198.51.100.7", "172.18.0.1", "198.51.100.7"},
		{"", "2001:db8::1", "", "2001:db8::1"},
		{"?lan=203.0.113.9", "", "192.168.1.5", "203.0.113.9"},
		{"", "", "1.2.3.4, ::ffff:192.168.1.5", "192.168.1.5"},
		{"", "", "", "192.0.2.1"},
		{"?lan=x%0Afake+line", "", "", "unknown"},
		{"", "nonsense", "", "unknown"},
		{"", "fe80::1%x\nfake", "", "fe80::1"},
	} {
		r := httptest.NewRequest("GET", "/"+c.query, nil)
		if c.cf != "" {
			r.Header.Set("Cf-Connecting-Ip", c.cf)
		}
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := clientIP(r); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}
