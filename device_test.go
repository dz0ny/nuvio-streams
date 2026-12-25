package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const tvUA = "Mozilla/5.0 (Linux; Android 13; Android TV) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"

var (
	hevc4K  = format{Codec: "hevc", Ten: true, UHD: true}
	hevc4KD = format{Codec: "hevc", Ten: true, UHD: true, DV: true}
	h264    = format{Codec: "h264"}
)

// bytesStreamer serves n bytes to every play.
type bytesStreamer struct {
	nopStreamer
	n int
}

func (s bytesStreamer) ServePlay(w http.ResponseWriter, r *http.Request, hash string, idx int) {
	w.Write(make([]byte, s.n))
}

type rig struct {
	t   *testing.T
	a   *addon
	h   http.Handler
	now time.Time
}

func newRig(t *testing.T) *rig {
	cfg := webCfg()
	cfg.Port = "8787"
	cfg.DataDir = t.TempDir()
	g := &rig{t: t, now: time.Unix(1e9, 0)}
	g.a = newAddon(cfg, bytesStreamer{n: 2 << 20}, &fakeTranscoder{dur: 60})
	g.a.devices.now = func() time.Time { return g.now }
	g.h = g.a.handler()
	return g
}

func hashN(n int) string { return fmt.Sprintf("%040x", n) }

// file makes torrent n a release of title in format f.
func (g *rig) file(n int, title string, f format) {
	g.a.devices.listed(hashN(n), title)
	g.a.mediaMu.Lock()
	g.a.media[g.a.hlsSource(hashN(n), 0, "")] = mediaInfo{Format: f, Duration: 60}
	g.a.mediaMu.Unlock()
}

func (g *rig) play(n int, from string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/tok/play/"+hashN(n)+"/0/a.mkv", nil)
	r.RemoteAddr = from + ":5000"
	r.Header.Set("User-Agent", tvUA)
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, r)
	return w
}

func (g *rig) want(n int, from string, converted bool) {
	g.t.Helper()
	w := g.play(n, from)
	if got := w.Code == http.StatusFound; got != converted {
		g.t.Errorf("file %d on %s: converted = %v, want %v", n, from, got, converted)
	}
	if converted && w.Header().Get("Location") != "/tok/hls/"+hashN(n)+"/0/index.m3u8" {
		g.t.Errorf("Location = %q", w.Header().Get("Location"))
	}
}

const tv, other = "192.168.1.50", "192.168.1.60"

// The evening from the log: two 4K releases dropped after 30 s, then 1080p.
func TestDeviceThatDropsHEVCGetsH264(t *testing.T) {
	g := newRig(t)
	g.file(1, "ep1", hevc4KD)
	g.file(2, "ep1", hevc4KD)
	g.file(3, "ep1", h264)
	g.want(1, tv, false)
	g.now = g.now.Add(30 * time.Second)
	g.want(2, tv, false)
	g.now = g.now.Add(31 * time.Second)
	g.want(3, tv, false)

	g.now = g.now.Add(time.Hour)
	g.file(4, "film", hevc4KD)
	g.file(5, "film", hevc4K)
	g.want(4, tv, true)
	g.want(4, other, false) // another device is not affected
	g.want(5, tv, false)    // without Dolby Vision it has not failed
	g.want(3, tv, false)

	// It is remembered over a restart, and tried again after a while.
	b := newDevices(g.a.cfg.DataDir)
	d := b.get("home/" + tv + "/Android TV")
	if !d.converts(hevc4KD, g.now) || d.converts(hevc4KD, g.now.Add(dropsKeep+time.Hour)) {
		t.Errorf("after a restart: %+v", d)
	}
}

func TestDropsThatProveNothing(t *testing.T) {
	for name, run := range map[string]func(*rig){
		"one release": func(g *rig) {
			g.play(1, tv)
			g.now = g.now.Add(30 * time.Second)
			g.play(3, tv)
		},
		"other titles": func(g *rig) {
			for _, n := range []int{1, 6, 7} {
				g.play(n, tv)
				g.now = g.now.Add(30 * time.Second)
			}
		},
		"watched for a while": func(g *rig) {
			for _, n := range []int{1, 2, 3} {
				g.play(n, tv)
				g.now = g.now.Add(dropWithin + time.Second)
			}
		},
		"nothing arrived": func(g *rig) {
			g.a.streamer = bytesStreamer{n: 1000}
			for _, n := range []int{1, 2, 3} {
				g.play(n, tv)
				g.now = g.now.Add(30 * time.Second)
			}
		},
	} {
		g := newRig(t)
		g.file(1, "a", hevc4K)
		g.file(2, "a", hevc4K)
		g.file(3, "a", h264)
		g.file(6, "b", hevc4K)
		g.file(7, "c", hevc4K)
		g.file(9, "z", hevc4K)
		run(g)
		if w := g.play(9, tv); w.Code == http.StatusFound {
			t.Errorf("%s: device was given a conversion", name)
		}
	}
}

func TestPlayingProvesAFormat(t *testing.T) {
	g := newRig(t)
	for i := 1; i <= 3; i++ {
		g.file(i, "a", hevc4K)
	}
	for i := 0; i < 8; i++ {
		g.play(3, tv)
		g.now = g.now.Add(30 * time.Second)
	}
	if d := g.a.devices.get("home/" + tv + "/Android TV"); len(d.Works) != 1 || d.Works[0].Format != hevc4K {
		t.Fatalf("works = %+v", d.Works)
	}
	g.now = g.now.Add(time.Hour)
	for _, n := range []int{1, 2, 3} { // flicking through releases later changes nothing
		g.want(n, tv, false)
		g.now = g.now.Add(20 * time.Second)
	}
	g.want(1, tv, false)
}

func TestDeviceModes(t *testing.T) {
	g := newRig(t)
	g.file(1, "a", hevc4K)
	g.file(2, "b", h264)
	g.play(2, tv)
	id := "home/" + tv + "/Android TV"
	post := func(form, origin string) int {
		r := httptest.NewRequest("POST", "/status/device", strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		r.SetBasicAuth("me", "pw")
		w := httptest.NewRecorder()
		g.h.ServeHTTP(w, r)
		return w.Code
	}
	if c := post("id="+id+"&mode=nohevc", "https://evil.example"); c != 403 {
		t.Errorf("cross-site choice = %d", c)
	}
	if c := post("id=nope&mode=nohevc", "http://example.com"); c != 400 {
		t.Errorf("unknown device = %d", c)
	}
	if c := post("id="+id+"&mode=x", "http://example.com"); c != 400 {
		t.Errorf("unknown mode = %d", c)
	}
	for _, c := range []struct {
		mode       string
		hevc, h264 bool
	}{{modeNoHEVC, true, false}, {modeConvert, true, true}, {modeOriginal, false, false}, {modeAuto, false, false}} {
		if code := post("id="+id+"&mode="+c.mode, "http://example.com"); code != http.StatusSeeOther {
			t.Fatalf("mode %q = %d", c.mode, code)
		}
		g.want(1, tv, c.hevc)
		g.want(2, tv, c.h264)
	}
	g.want(1, tv, false)
	body := authGet(g.h, "/status", "pw").Body.String()
	for _, s := range []string{"Android TV at " + tv, "No H.265", `action="/status/device"`, "4K H.265 10-bit", "last got"} {
		if !strings.Contains(body, s) {
			t.Errorf("status page misses %q", s)
		}
	}
}

func TestConvertedPlaylistNeedsTheToken(t *testing.T) {
	g := newRig(t)
	t.Cleanup(g.a.stopHLS)
	g.file(1, "a", hevc4K)
	if w := get(g.h, "/tok/hls/"+hashN(1)+"/0/index.m3u8", nil); w.Code != 200 || !strings.HasPrefix(w.Body.String(), "#EXTM3U") {
		t.Errorf("playlist = %d", w.Code)
	}
	if w := get(g.h, "/tok/hls/"+hashN(1)+"/0/1.ts", nil); w.Code != 200 || w.Body.String() != "ts 1" {
		t.Errorf("segment = %d %q", w.Code, w.Body.String())
	}
	if w := get(g.h, "/wrong/hls/"+hashN(1)+"/0/index.m3u8", nil); w.Code != 404 {
		t.Errorf("wrong token = %d", w.Code)
	}
}

// Our own FFmpeg must always read the original, or a conversion would feed
// on itself.
func TestFFmpegReadsTheOriginal(t *testing.T) {
	g := newRig(t)
	g.file(1, "a", hevc4K)
	g.want(1, "127.0.0.1", false)
	if l := g.a.devices.all(); len(l) != 0 {
		t.Errorf("devices = %+v", l)
	}
}

func TestIdentify(t *testing.T) {
	d := newDevices("")
	d.gateway = netip.MustParseAddr("172.18.0.1")
	home := func(ip netip.Addr) bool { return ip == netip.MustParseAddr("203.0.113.7") }
	for _, c := range []struct{ remote, xff, cf, want string }{
		{"192.168.1.5", "", "", "home/192.168.1.5/Android TV"},
		{"172.18.0.3", "::ffff:192.168.1.5", "", "home/192.168.1.5/Android TV"},
		{"172.18.0.3", "127.0.0.1", "", "home/Android TV"},
		{"172.18.0.1", "", "", "home/Android TV"},
		{"172.18.0.9", "1.2.3.4", "203.0.113.7", "home/Android TV"},
		{"172.18.0.9", "", "198.51.100.1", "away/198.51.100.1/Android TV"},
		{"172.18.0.9", "100.90.1.2", "", "away/100.90.1.2/Android TV"},
		{"172.18.0.9", "203.0.113.7", "", "home/203.0.113.7/Android TV"},
		{"172.18.0.9", "", "2001:db8:1:2:3::4", "away/2001:db8:1:2::/64/Android TV"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote + ":1"
		r.Header.Set("User-Agent", tvUA)
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.cf != "" {
			r.Header.Set("Cf-Connecting-Ip", c.cf)
		}
		if id, _ := d.identify(r, home); id != c.want {
			t.Errorf("%+v: id %q", c, id)
		}
	}
	if gw := parseGateway("Iface Destination Gateway\neth0 00000000 010012AC 0003\n"); gw.String() != "172.18.0.1" {
		t.Errorf("gateway = %s", gw)
	}
}

func TestParseProbe(t *testing.T) {
	m, err := parseProbe([]byte(`{"streams":[
	 {"codec_type":"video","codec_name":"mjpeg","width":600,"height":900,"disposition":{"attached_pic":1}},
	 {"codec_type":"video","codec_name":"hevc","pix_fmt":"yuv420p10le","width":3840,"height":1600,"color_transfer":"smpte2084",
	  "side_data_list":[{"side_data_type":"DOVI configuration record"}]},
	 {"codec_type":"audio","codec_name":"eac3"}],"format":{"duration":"3600.5"}}`))
	if err != nil || m != (mediaInfo{hevc4KD, 3600.5, "smpte2084", 3840, 1600}) {
		t.Errorf("probe = %+v %v", m, err)
	}
	if s := m.Format.String(); s != "4K H.265 10-bit Dolby Vision" {
		t.Errorf("name = %q", s)
	}
	if _, err := parseProbe([]byte(`{"format":{}}`)); err == nil {
		t.Error("a file without a duration must be refused")
	}
}

func TestDamagedDeviceListIsIgnored(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "devices.json"), []byte("{"), 0o600)
	if l := newDevices(dir).all(); len(l) != 0 {
		t.Errorf("devices = %+v", l)
	}
}

func TestAwayFromHomeEverythingIsConverted(t *testing.T) {
	var hits int32
	tor := upstream(t, 200, `{"streams":[{"name":"T\n1080p","title":"X 1080p","infoHash":"`+hashN(1)+`","fileIdx":0,"behaviorHints":{"filename":"X.mkv"}}]}`, &hits, nil)
	g := newRig(t)
	g.a.upstream.base = tor.URL
	g.file(1, "movie/tt1", h264)
	req := func(path, cf, ua string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "192.168.1.9:1"
		r.Header.Set("User-Agent", ua)
		if cf != "" {
			r.Header.Set("Cf-Connecting-Ip", cf)
		}
		w := httptest.NewRecorder()
		g.h.ServeHTTP(w, r)
		return w
	}
	link := func(cf string) string {
		return streamsOf(t, req("/tok/stream/movie/tt1.json", cf, "okhttp/5"))[0]["url"].(string)
	}
	const out = "198.51.100.1"
	if u := link(out); !strings.HasSuffix(u, "/tok/hls/"+hashN(1)+"/0/index.m3u8") {
		t.Errorf("away link = %s", u)
	}
	if u := link(""); !strings.Contains(u, "/tok/play/") {
		t.Errorf("home link = %s", u)
	}
	play := "/tok/play/" + hashN(1) + "/0/a.mkv"
	if w := req(play, out, tvUA); w.Code != http.StatusFound { // even plain H.264
		t.Errorf("away play = %d", w.Code)
	}
	if w := req("/tok/hls/"+hashN(1)+"/0/index.m3u8", out, tvUA); w.Code != 200 {
		t.Errorf("away playlist = %d", w.Code)
	}
	id := "away/" + out + "/Android TV"
	t.Cleanup(g.a.stopHLS)
	if w := req("/tok/hls/"+hashN(1)+"/0/1.ts?q=720", out, tvUA); w.Code != 200 {
		t.Errorf("away segment = %d", w.Code)
	}
	if d := g.a.devices.get(id); d.Last != "H.264 720p, converted from H.264" {
		t.Errorf("device = %+v", d)
	}
	// choosing Original on the status page brings the file itself back
	g.a.devices.setMode(id, modeOriginal)
	if w := req(play, out, tvUA); w.Code != 200 {
		t.Errorf("away play in original mode = %d", w.Code)
	}
	if u := link(out); !strings.Contains(u, "/tok/play/") {
		t.Errorf("away link in original mode = %s", u)
	}
}

func TestAppName(t *testing.T) {
	for ua, want := range map[string]string{
		"NuvioTV/MPVKit": "Apple TV",
		"libmpv":         "mpv player",
		tvUA:             "Android TV",
		"":               "Other player",
	} {
		if got := appName(ua); got != want {
			t.Errorf("%q = %q, want %q", ua, got, want)
		}
	}
}
