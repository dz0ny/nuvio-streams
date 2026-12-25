package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Playback through the Cloudflare tunnel (the relay) leaves the house and
// comes back. A device at home, recognised by sharing our public address, is
// redirected to LocalURL instead. The redirect carries localMark, so the
// server sees whether the device got there; when it did not, its retries are
// served over the relay for a while.
const (
	localMark  = "lan"
	localWait  = 5 * time.Second  // a redirect not followed by then has failed
	localTries = 4                // so have this many without one arriving
	localRetry = 10 * time.Minute // how long a failure keeps a device on the relay
	routeQuiet = 10 * time.Minute // a play is logged again after a pause this long
)

type localClient struct {
	since time.Time // first redirect not yet followed; zero when none is
	tries int
	down  time.Time // LAN is not tried again before this
	seen  time.Time
}

type localRoute struct {
	url string // origin on the home network; "" turns this off
	now func() time.Time

	mu      sync.Mutex
	fixed   []netip.Prefix // HOME_NETWORKS
	home    []netip.Prefix // our own public addresses, looked up
	clients map[netip.Addr]*localClient
	logged  map[string]time.Time // last request of each play already logged
}

func newLocalRoute(cfg Config) *localRoute {
	return &localRoute{url: strings.TrimRight(cfg.LocalURL, "/"), fixed: cfg.HomeNetworks,
		now: time.Now, clients: map[netip.Addr]*localClient{}, logged: map[string]time.Time{}}
}

func (l *localRoute) setHome(p []netip.Prefix) {
	l.mu.Lock()
	l.home = p
	l.mu.Unlock()
}

// The routes a play request can take, as logged.
const (
	routeLocal   = "local, sent on from the relay"
	routeDirect  = "local or direct, not through Cloudflare"
	routeSent    = "sending the device to the home address"
	routeOff     = "relay, LOCAL_URL is not set"
	routeAway    = "relay, the device is not at home"
	routeNoReach = "relay, the device did not reach the home address"
)

// redirect returns where on the home network to send a play request that came
// over the relay, or "" to serve it here, and the route that makes.
func (l *localRoute) redirect(r *http.Request) (to, route string) {
	// Only Cloudflare sets this. Forging it gains nothing: the target is
	// ours and needs the same token.
	cf := r.Header.Get("Cf-Connecting-Ip")
	if l.url == "" {
		if cf == "" {
			return "", routeDirect
		}
		return "", routeOff
	}
	if q := r.URL.Query().Get(localMark); q != "" {
		if from, err := netip.ParseAddr(q); err == nil {
			l.arrived(from)
		}
		return "", routeLocal
	}
	if cf == "" {
		return "", routeDirect
	}
	ip, err := netip.ParseAddr(cf)
	if err != nil {
		return "", routeAway
	}
	ip = ip.Unmap()
	if ok, why := l.try(ip); !ok {
		return "", why
	}
	q := r.URL.Query()
	q.Set(localMark, ip.String())
	return l.url + r.URL.EscapedPath() + "?" + q.Encode(), routeSent
}

// clientIP is the address a play came from: the public one for a play over
// the relay, else the one on the home network. It is "unknown" for anything
// that is not an address, so a request cannot write its own log lines.
func clientIP(r *http.Request) string {
	client := r.URL.Query().Get(localMark)
	if client == "" {
		client = r.Header.Get("Cf-Connecting-Ip")
	}
	if client == "" {
		f := r.Header.Get("X-Forwarded-For")
		client = strings.TrimSpace(f[strings.LastIndexByte(f, ',')+1:])
	}
	if client == "" {
		client, _, _ = net.SplitHostPort(r.RemoteAddr)
	}
	ip, err := netip.ParseAddr(client)
	if err != nil {
		return "unknown"
	}
	return ip.Unmap().WithZone("").String()
}

// logRoute logs the route of a play, and who asked for it, once, not for each of the many range
// requests a player makes. It reports whether it did.
func (l *localRoute) logRoute(r *http.Request, hash string, idx int, route string) bool {
	client := clientIP(r)
	key := fmt.Sprintf("%s %s/%d %s", client, hash, idx, route)
	l.mu.Lock()
	now := l.now()
	last, seen := l.logged[key]
	for k, t := range l.logged {
		if now.Sub(t) >= routeQuiet {
			delete(l.logged, k)
		}
	}
	l.logged[key] = now
	l.mu.Unlock()
	if seen && now.Sub(last) < routeQuiet {
		return false
	}
	log.Printf("play %s/%d: %s, from %s (%s)", hash, idx, route, client, appName(r.UserAgent()))
	return true
}

// arrived notes that a device reached the home address.
func (l *localRoute) arrived(ip netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.clients[ip]; c != nil {
		c.since, c.tries, c.down = time.Time{}, 0, time.Time{}
	}
}

// try reports whether to send a device to the home address now, and the
// route it takes when not.
func (l *localRoute) try(ip netip.Addr) (ok bool, why string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !inAny(l.fixed, ip) && !inAny(l.home, ip) {
		return false, routeAway
	}
	now := l.now()
	for k, c := range l.clients {
		if now.Sub(c.seen) > 24*time.Hour {
			delete(l.clients, k)
		}
	}
	c := l.clients[ip]
	if c == nil {
		c = &localClient{}
		l.clients[ip] = c
	}
	c.seen = now
	if now.Before(c.down) {
		return false, routeNoReach
	}
	if !c.since.IsZero() && (now.Sub(c.since) >= localWait || c.tries >= localTries) {
		c.since, c.tries, c.down = time.Time{}, 0, now.Add(localRetry)
		log.Printf("local: a device at home did not reach %s, using the relay for %s", l.url, localRetry)
		return false, routeNoReach
	}
	if c.since.IsZero() {
		c.since = now
	}
	c.tries++
	return true, ""
}

// awayRoute is the route of a play from outside, as redirect names it.
func (l *localRoute) awayRoute(r *http.Request) string {
	switch {
	case r.Header.Get("Cf-Connecting-Ip") == "":
		return routeDirect
	case l.url == "":
		return routeOff
	}
	return routeAway
}

// atHome reports whether a public address is one of ours.
func (l *localRoute) atHome(ip netip.Addr) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return inAny(l.fixed, ip) || inAny(l.home, ip)
}

func inAny(ps []netip.Prefix, ip netip.Addr) bool {
	for _, p := range ps {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// watch keeps our public addresses current until ctx ends.
func (l *localRoute) watch(ctx context.Context) {
	if l.url == "" {
		return
	}
	last := ""
	for {
		var home []netip.Prefix
		for _, network := range []string{"tcp4", "tcp6"} {
			if p, err := publicPrefix(ctx, network); err == nil {
				home = append(home, p)
			}
		}
		// Keep the last answer through an outage.
		if len(home) > 0 {
			l.setHome(home)
			if s := fmt.Sprint(home); s != last {
				last = s
				log.Printf("local: devices at home play from %s (%d public addresses found)", l.url, len(home))
			}
		}
		wait := 10 * time.Minute
		if len(home) == 0 {
			wait = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// publicPrefix asks Cloudflare which address we reach it from.
func publicPrefix(ctx context.Context, network string) (netip.Prefix, error) {
	c := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://cloudflare.com/cdn-cgi/trace", nil)
	if err != nil {
		return netip.Prefix{}, err
	}
	res, err := c.Do(req)
	if err != nil {
		return netip.Prefix{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	if err != nil {
		return netip.Prefix{}, err
	}
	p, ok := parseTrace(string(b))
	if !ok {
		return p, fmt.Errorf("no address in the reply")
	}
	return p, nil
}

// parseTrace reads the ip= line of /cdn-cgi/trace: the address itself for
// IPv4, which a home shares, and its /64 network for IPv6.
func parseTrace(s string) (netip.Prefix, bool) {
	for _, line := range strings.Split(s, "\n") {
		v, ok := strings.CutPrefix(line, "ip=")
		if !ok {
			continue
		}
		ip, err := netip.ParseAddr(strings.TrimSpace(v))
		if err != nil {
			return netip.Prefix{}, false
		}
		ip = ip.Unmap()
		bits := 32
		if ip.Is6() {
			bits = 64
		}
		p, err := ip.Prefix(bits)
		return p, err == nil
	}
	return netip.Prefix{}, false
}

func parsePrefixes(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
		if !strings.Contains(f, "/") {
			ip, err := netip.ParseAddr(f)
			if err != nil {
				return nil, fmt.Errorf("HOME_NETWORKS: %w", err)
			}
			out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, fmt.Errorf("HOME_NETWORKS: %w", err)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}
