package main

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Players do not say what they can decode, so the server learns it. A format
// that kept playing works. A release dropped soon after it started, for
// another release of the same title, counts against its format; after enough
// of those the device gets H.264 instead (see webHLS).
const (
	playedFor  = 3 * time.Minute     // of steady reading means the format works
	dropWithin = 90 * time.Second    // from start to the next release
	dropBytes  = 1 << 20             // a player that got less had nothing to decode
	dropsMax   = 2                   // releases dropped before converting
	dropsKeep  = 30 * 24 * time.Hour // then the original is tried again
	probeWait  = 25 * time.Second    // longest a play waits to learn its format
)

// What a device is sent, chosen on the status page.
const (
	modeAuto     = ""
	modeOriginal = "original"
	modeNoHEVC   = "nohevc"
	modeConvert  = "convert"
)

type verdict struct {
	Format format    `json:"format"`
	Hash   string    `json:"hash,omitempty"`
	At     time.Time `json:"at"`
}

type device struct {
	ID    string    `json:"id"`
	Name  string    `json:"name"`
	Mode  string    `json:"mode,omitempty"`
	Seen  time.Time `json:"seen"`
	Last  string    `json:"last,omitempty"` // what it was sent last
	Works []verdict `json:"works,omitempty"`
	Drops []verdict `json:"drops,omitempty"`
}

// fails reports whether f, or something no harder to decode, was dropped
// often enough and nothing at least as hard ever played.
func (d *device) fails(f format, now time.Time) bool {
	for _, v := range d.Works {
		if f.within(v.Format) {
			return false
		}
	}
	hashes := map[string]bool{}
	for _, v := range d.Drops {
		if v.Format.within(f) && now.Sub(v.At) < dropsKeep {
			hashes[v.Hash] = true
		}
	}
	return len(hashes) >= dropsMax
}

// always reports whether the device, known as id, gets every video converted:
// the internet connection is the limit for one away from home.
func (d *device) always(id string) bool {
	return d.Mode == modeConvert || isAway(id) && d.Mode != modeOriginal
}

// converts reports whether the device gets f converted.
func (d *device) converts(f format, now time.Time) bool {
	switch d.Mode {
	case modeOriginal:
		return false
	case modeConvert:
		return true
	case modeNoHEVC:
		if f.Codec == "hevc" {
			return true
		}
	}
	return !f.basic() && d.fails(f, now)
}

// playing is one file being read by one device.
type playing struct {
	hash, title string
	src         string
	first, last time.Time
	ready       time.Time // when the player had dropBytes
	active      time.Duration
	bytes       int64
	judged      bool
}

type devices struct {
	path    string // "" keeps everything in memory
	now     func() time.Time
	gateway netip.Addr // the container's gateway, which hides who connects

	mu    sync.Mutex
	list  map[string]*device
	plays map[string]map[string]*playing // by device, then source
	title map[string]string              // by torrent: the title it was last listed for
	most  map[string]int                 // by app: the height it gets at most away from home
}

func newDevices(dataDir string) *devices {
	d := &devices{now: time.Now, gateway: defaultGateway(), list: map[string]*device{},
		plays: map[string]map[string]*playing{}, title: map[string]string{}, most: map[string]int{}}
	if dataDir == "" {
		return d
	}
	d.path = filepath.Join(dataDir, "devices.json")
	if b, err := os.ReadFile(d.path); err == nil {
		var l []*device
		if err := json.Unmarshal(b, &l); err != nil {
			log.Printf("devices: %v", err)
		}
		for _, x := range l {
			d.list[x.ID] = x
		}
	}
	if b, err := os.ReadFile(d.mostPath()); err == nil {
		if err := json.Unmarshal(b, &d.most); err != nil || d.most == nil {
			log.Printf("quality choices: %v", err)
			d.most = map[string]int{}
		}
	}
	return d
}

// save writes the list. Callers hold d.mu.
func (d *devices) save() {
	if d.path == "" {
		return
	}
	b, err := json.Marshal(d.sorted())
	if err == nil {
		if err = os.WriteFile(d.path+".tmp", b, 0o600); err == nil {
			err = os.Rename(d.path+".tmp", d.path)
		}
	}
	if err != nil {
		log.Printf("devices: %v", err)
	}
}

func (d *devices) sorted() []device {
	out := make([]device, 0, len(d.list))
	for _, x := range d.list {
		c := *x
		c.Works, c.Drops = append([]verdict(nil), x.Works...), append([]verdict(nil), x.Drops...)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seen.After(out[j].Seen) })
	return out
}

func (d *devices) all() []device {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sorted()
}

func (d *devices) setMode(id, mode string) bool {
	switch mode {
	case modeAuto, modeOriginal, modeNoHEVC, modeConvert:
	default:
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	x := d.list[id]
	if x == nil {
		return false
	}
	if x.Mode = mode; mode == modeAuto {
		x.Drops = nil // choosing Auto also starts learning over
	}
	d.save()
	return true
}

func (d *devices) listed(hash, title string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.title) > 20000 {
		clear(d.title)
	}
	d.title[hash] = title
}

// titleOf is the title a torrent was last listed for, such as movie/tt1.
func (d *devices) titleOf(hash string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.title[hash]
}

// appName tells players apart as far as their user agent does.
func appName(ua string) string {
	for _, p := range [][2]string{{"Android TV", "Android TV"}, {"BRAVIA", "Android TV"}, {"Apple TV", "Apple TV"},
		{"AppleTV", "Apple TV"}, {"NuvioTV/MPVKit", "Apple TV"}, {"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Tizen", "Samsung TV"}, {"Web0S", "LG TV"},
		{"webOS", "LG TV"}, {"Vega", "Fire TV"}, {"Android", "Android"}, {"ExoPlayer", "Android"}, {"okhttp", "Android"},
		{"Darwin", "Apple device"}, {"AppleCoreMedia", "Apple device"}, {"Macintosh", "Mac"}, {"Windows", "Windows"}} {
		if strings.Contains(ua, p[0]) {
			return p[1]
		}
	}
	if strings.Contains(ua, "Lavf") || strings.Contains(ua, "mpv") {
		return "mpv player"
	}
	return "Other player"
}

// identify names the device behind a play request: its address on the home
// network plus the app. Where a proxy hides that address, home devices are
// told apart by app only.
func (d *devices) identify(r *http.Request, atHome func(netip.Addr) bool) (id, name string) {
	app := appName(r.UserAgent())
	if ip, err := netip.ParseAddr(r.Header.Get("Cf-Connecting-Ip")); err == nil {
		if ip = ip.Unmap(); !atHome(ip) {
			return away(ip, app)
		}
		return "home/" + app, app + " at home"
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		host = strings.TrimSpace(f[strings.LastIndexByte(f, ',')+1:])
	}
	ip, err := netip.ParseAddr(host)
	if ip = ip.Unmap(); err != nil || ip.IsLoopback() || ip == d.gateway {
		return "home/" + app, app + " at home"
	}
	ip = ip.WithZone("")
	// A VPN or an open port brings devices in without Cloudflare.
	if !ip.IsPrivate() && !ip.IsLinkLocalUnicast() && !atHome(ip) {
		return away(ip, app)
	}
	return "home/" + ip.String() + "/" + app, app + " at " + ip.String()
}

const awayPrefix = "away/"

func away(ip netip.Addr, app string) (id, name string) {
	where := ip.String()
	if ip.Is6() { // devices change the rest of the address daily
		p, _ := ip.Prefix(64)
		where = p.String()
	}
	return awayPrefix + where + "/" + app, app + " away (" + where + ")"
}

// isAway reports whether an identified device is outside the home network.
func isAway(id string) bool { return strings.HasPrefix(id, awayPrefix) }

// wantsOriginal reports whether any app at the address of id is set to get
// originals. Apps list streams under another name than they play them with.
func (d *devices) wantsOriginal(id string) bool {
	where := id[:strings.LastIndexByte(id, '/')+1]
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, x := range d.list {
		if x.Mode == modeOriginal && strings.HasPrefix(k, where) {
			return true
		}
	}
	return false
}

// isInternal reports our own FFmpeg reading a file.
func isInternal(r *http.Request) bool {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback() && r.Header.Get("X-Forwarded-For") == "" && r.Header.Get("Cf-Connecting-Ip") == ""
}

// start notes that a device opened a file, and judges the release of the same
// title it left for it. known looks up a source's format.
func (d *devices) start(id, name, hash, src string, known func(string) (format, bool)) *playing {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	x := d.list[id]
	if x == nil {
		x = &device{ID: id, Name: name}
		d.list[id] = x
		x.Seen = now
		d.save()
	}
	x.Seen = now
	ps := d.plays[id]
	if ps == nil {
		ps = map[string]*playing{}
		d.plays[id] = ps
	}
	p := ps[src]
	if p == nil || now.Sub(p.last) > dropWithin && !p.judged {
		p = &playing{hash: hash, src: src, title: d.title[hash], first: now, last: now}
		ps[src] = p
	}
	for s, o := range ps {
		if s == src {
			continue
		}
		if now.Sub(o.last) > time.Hour {
			delete(ps, s)
			continue
		}
		// Waiting on slow peers for most of that time is no fault of the format.
		if o.judged || o.title == "" || o.title != p.title || o.hash == hash || now.Sub(o.first) > dropWithin ||
			o.ready.IsZero() || o.ready.Sub(o.first) > now.Sub(o.first)/2 {
			continue
		}
		f, ok := known(s)
		if !ok || f.basic() || f.Codec == "" {
			continue
		}
		o.judged = true
		x.Drops = append(x.Drops, verdict{f, o.hash, now})
		if len(x.Drops) > 50 {
			x.Drops = x.Drops[len(x.Drops)-50:]
		}
		log.Printf("device %s: dropped %s after %s", x.Name, f, now.Sub(o.first).Round(time.Second))
		d.save()
	}
	return p
}

// progress counts n bytes a player took.
func (d *devices) progress(id string, p *playing, n int, known func(string) (format, bool)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	p.bytes += int64(n)
	if p.ready.IsZero() && p.bytes >= dropBytes {
		p.ready = now
	}
	p.active += min(now.Sub(p.last), time.Minute)
	p.last = now
	x := d.list[id]
	if p.judged || p.active < playedFor || x == nil {
		return
	}
	f, ok := known(p.src)
	if !ok || f.Codec == "" {
		return
	}
	p.judged = true
	for _, v := range x.Works {
		if f.within(v.Format) {
			return
		}
	}
	x.Works = append(x.Works, verdict{Format: f, At: now})
	log.Printf("device %s: plays %s", x.Name, f)
	d.save()
}

// get returns a copy of the device, or an empty one.
func (d *devices) get(id string) device {
	d.mu.Lock()
	defer d.mu.Unlock()
	if x := d.list[id]; x != nil {
		return *x
	}
	return device{}
}

func (d *devices) sent(id, what string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if x := d.list[id]; x != nil && x.Last != what {
		x.Last = what
		log.Printf("device %s: sending %s", x.Name, what)
	}
}

// playWriter reports what a player takes.
type playWriter struct {
	http.ResponseWriter
	took func(int)
}

func (w *playWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		w.took(n)
	}
	return n, err
}

func (w *playWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// adapt prepares a play for the device asking. It returns the writer to serve
// the original through, or nil once it has sent the device to a conversion.
func (a *addon) adapt(w http.ResponseWriter, r *http.Request, hash string, idx int) http.ResponseWriter {
	if a.transcoder == nil || r.Method == http.MethodHead && !a.mayConvert(r) {
		return w
	}
	id, name := a.devices.identify(r, a.local.atHome)
	ep := r.URL.Query().Get("ep")
	if !tagRe.MatchString(ep) {
		ep = ""
	}
	src := a.hlsSource(hash, idx, ep)
	p := a.devices.start(id, name, hash, src, a.knownFormat)
	dev := a.devices.get(id)
	if dev.always(id) {
		a.toConverted(w, r, hash, idx, ep)
		return nil
	}
	if dev.Mode != modeAuto || len(dev.Drops) > 0 {
		// Only devices known to have trouble wait for the file's format.
		ctx, cancel := context.WithTimeout(r.Context(), probeWait)
		m, err := a.probe(ctx, src)
		cancel()
		if err == nil && dev.converts(m.Format, a.devices.now()) {
			a.toConverted(w, r, hash, idx, ep)
			return nil
		}
		if err == nil {
			a.devices.sent(id, "the original, "+m.Format.String())
		}
	} else if _, ok := a.knownFormat(src); !ok {
		go a.learnFormat(id, src)
	} else {
		f, _ := a.knownFormat(src)
		a.devices.sent(id, "the original, "+f.String())
	}
	return &playWriter{w, func(n int) { a.devices.progress(id, p, n, a.knownFormat) }}
}

// toConverted sends a player on to the converted stream.
func (a *addon) toConverted(w http.ResponseWriter, r *http.Request, hash string, idx int, ep string) {
	to := "/" + url.PathEscape(a.cfg.Token) + "/hls/" + hash + "/" + strconv.Itoa(idx) + "/index.m3u8"
	if ep != "" {
		to += "?ep=" + ep
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, to, http.StatusFound)
}

// deviceHLS serves conversions to players, noting who plays one.
func (a *addon) deviceHLS(w http.ResponseWriter, r *http.Request) {
	hash := strings.ToLower(r.PathValue("hash"))
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if r.PathValue("file") != "index.m3u8" || !hashRe.MatchString(hash) || err != nil || a.transcoder == nil {
		a.webHLS(w, r)
		return
	}
	id, name := a.devices.identify(r, a.local.atHome)
	ep := r.URL.Query().Get("ep")
	if !tagRe.MatchString(ep) {
		ep = ""
	}
	src := a.hlsSource(hash, idx, ep)
	a.devices.start(id, name, hash, src, a.knownFormat)
	if isAway(id) { // the stream list links here directly
		a.local.logRoute(r, hash, idx, a.local.awayRoute(r))
	}
	a.webHLS(w, r)
}

// mayConvert reports whether the asking device might be sent a conversion.
func (a *addon) mayConvert(r *http.Request) bool {
	id, _ := a.devices.identify(r, a.local.atHome)
	d := a.devices.get(id)
	return d.always(id) || d.Mode != modeAuto || len(d.Drops) > 0
}

func (a *addon) knownFormat(src string) (format, bool) {
	a.mediaMu.Lock()
	defer a.mediaMu.Unlock()
	m, ok := a.media[src]
	return m.Format, ok
}

// learnFormat probes a file in the background, once at a time.
func (a *addon) learnFormat(id, src string) {
	if _, busy := a.probing.LoadOrStore(src, true); busy {
		return
	}
	defer a.probing.Delete(src)
	if m, err := a.probe(context.Background(), src); err != nil {
		log.Printf("format of a file: %v", err)
	} else {
		a.devices.sent(id, "the original, "+m.Format.String())
	}
}

// statusDevice stores the choice made for a device on the status page.
func (a *addon) statusDevice(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(w, r) {
		return
	}
	if !a.devices.setMode(r.PostFormValue("id"), r.PostFormValue("mode")) {
		http.Error(w, "unknown device or choice", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/status", http.StatusSeeOther)
}

type deviceMode struct {
	Mode, Label string
	On          bool
}

type deviceRow struct {
	ID, Name, Detail string
	Modes            []deviceMode
}

func (a *addon) deviceRows() []deviceRow {
	var out []deviceRow
	now := a.devices.now()
	for _, d := range a.devices.all() {
		parts := []string{"used " + ago(d.Seen)}
		if d.Last != "" {
			parts = append(parts, "last got "+d.Last)
		}
		for _, v := range d.Works {
			parts = append(parts, "plays "+v.Format.String())
		}
		said := map[format]bool{}
		for _, v := range d.Drops {
			if !said[v.Format] && d.fails(v.Format, now) {
				said[v.Format] = true
				parts = append(parts, fmt.Sprintf("can't play %s", v.Format))
			}
		}
		row := deviceRow{ID: d.ID, Name: d.Name, Detail: strings.Join(parts, " · ")}
		for _, m := range [][2]string{{modeAuto, "Auto"}, {modeOriginal, "Original"}, {modeNoHEVC, "No H.265"}, {modeConvert, "Always convert"}} {
			row.Modes = append(row.Modes, deviceMode{m[0], m[1], d.Mode == m[0]})
		}
		out = append(out, row)
	}
	return out
}

// defaultGateway is the IPv4 gateway on Linux, else the zero address.
func defaultGateway() netip.Addr {
	b, _ := os.ReadFile("/proc/net/route")
	return parseGateway(string(b))
}

func parseGateway(routes string) netip.Addr {
	for _, l := range strings.Split(routes, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || f[1] != "00000000" {
			continue
		}
		if b, err := hex.DecodeString(f[2]); err == nil && len(b) == 4 {
			var ip [4]byte
			binary.LittleEndian.PutUint32(ip[:], binary.BigEndian.Uint32(b))
			return netip.AddrFrom4(ip)
		}
	}
	return netip.Addr{}
}
