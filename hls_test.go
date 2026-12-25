package main

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTranscoder struct {
	mu       sync.Mutex
	dur      float64
	probeErr error
	probes   int
	srcs     []string
	segs     []string
	stops    []int
}

func (f *fakeTranscoder) Probe(ctx context.Context, src string) (mediaInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probes++
	f.srcs = append(f.srcs, src)
	return mediaInfo{Duration: f.dur}, f.probeErr
}

// Encode writes three segments from firstSeg on, each complete before it
// appears (as ffmpeg's temp_file flag does), stopping early at stop, then
// idles until cancelled.
func (f *fakeTranscoder) Encode(ctx context.Context, src, hdr string, q quality, firstSeg, stop int, dir string) error {
	f.mu.Lock()
	f.segs = append(f.segs, fmt.Sprint(firstSeg))
	f.stops = append(f.stops, stop)
	f.mu.Unlock()
	for n := firstSeg; n < firstSeg+3; n++ {
		if n == stop {
			return nil
		}
		p := filepath.Join(dir, fmt.Sprintf("%d.ts", n))
		os.WriteFile(p+".tmp", []byte(fmt.Sprintf("ts %d", n)), 0o644)
		os.Rename(p+".tmp", p)
	}
	<-ctx.Done()
	return ctx.Err()
}

func hlsServer(t *testing.T, tr Transcoder) (Config, *addon) {
	cfg := webCfg()
	cfg.Port = "8787"
	cfg.DataDir = t.TempDir()
	a := newAddon(cfg, nopStreamer{}, tr)
	return cfg, a
}

func TestHLSPlaylist(t *testing.T) {
	tr := &fakeTranscoder{dur: 20}
	_, a := hlsServer(t, tr)
	h := a.handler()
	path := "/web/hls/" + hashA + "/2/index.m3u8?ep=S01E02"
	if w := authGet(h, path, ""); w.Code != 401 {
		t.Fatalf("playlist without password = %d", w.Code)
	}
	w := authGet(h, path, "pw")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/vnd.apple.mpegurl" {
		t.Fatalf("playlist = %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	want := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXTINF:6.000,\n0.ts?v=4&ep=S01E02\n#EXTINF:6.000,\n1.ts?v=4&ep=S01E02\n#EXTINF:6.000,\n2.ts?v=4&ep=S01E02\n#EXTINF:2.000,\n3.ts?v=4&ep=S01E02\n#EXT-X-ENDLIST\n"
	if w.Body.String() != want {
		t.Errorf("playlist =\n%s\nwant\n%s", w.Body.String(), want)
	}
	if tr.srcs[0] != "http://127.0.0.1:8787/tok/play/"+hashA+"/2/video?ep=S01E02" {
		t.Errorf("probe source = %s", tr.srcs[0])
	}
	authGet(h, path, "pw")
	if tr.probes != 1 {
		t.Errorf("duration must be cached, probed %d times", tr.probes)
	}
}

func TestHLSSegments(t *testing.T) {
	tr := &fakeTranscoder{dur: 120} // 20 segments
	_, a := hlsServer(t, tr)
	t.Cleanup(a.stopHLS)
	h := a.handler()
	base := "/web/hls/" + hashA + "/-1/"
	get := func(p string) *httptest.ResponseRecorder { return authGet(h, base+p, "pw") }
	if w := get("2.ts"); w.Code != 200 || w.Body.String() != "ts 2" || w.Header().Get("Content-Type") != "video/mp2t" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("segment 2 = %d %q %q", w.Code, w.Body.String(), w.Header().Get("Content-Type"))
	}
	if w := get("3.ts"); w.Body.String() != "ts 3" {
		t.Errorf("segment 3 = %q", w.Body.String())
	}
	tr.mu.Lock()
	got := strings.Join(tr.segs, ",")
	tr.mu.Unlock()
	if got != "2" {
		t.Errorf("following segments must reuse the running encoder, runs = %s", got)
	}
	if w := get("15.ts"); w.Body.String() != "ts 15" { // seek ahead
		t.Errorf("segment 15 = %q", w.Body.String())
	}
	if w := get("0.ts"); w.Body.String() != "ts 0" { // seek back
		t.Errorf("segment 0 = %q", w.Body.String())
	}
	// (after segment 0 arrives the encoder may go on to fill the gap after 4)
	tr.mu.Lock()
	got = strings.Join(tr.segs, ",")
	tr.mu.Unlock()
	if !strings.HasPrefix(got, "2,15,0") {
		t.Errorf("seeks must restart the encoder there, runs = %s", got)
	}
	for _, p := range []string{"20.ts", "-1.ts", "x.ts", "index.txt", "out.m3u8"} {
		if w := get(p); w.Code != 404 {
			t.Errorf("%s = %d, want 404", p, w.Code)
		}
	}
	if w := authGet(h, base+"0.ts", ""); w.Code != 401 {
		t.Errorf("segment without password = %d", w.Code)
	}
	if w := authGet(h, "/web/hls/nothex/0/index.m3u8", "pw"); w.Code != 400 {
		t.Errorf("bad hash = %d", w.Code)
	}
}

func TestHLSProbeFailure(t *testing.T) {
	_, a := hlsServer(t, &fakeTranscoder{probeErr: errors.New("no peers")})
	if w := authGet(a.handler(), "/web/hls/"+hashA+"/0/index.m3u8", "pw"); w.Code != 502 {
		t.Errorf("probe failure = %d, want 502", w.Code)
	}
}

func TestHLSWithoutFFmpeg(t *testing.T) {
	_, a := hlsServer(t, nil)
	if w := authGet(a.handler(), "/web/hls/"+hashA+"/0/index.m3u8", "pw"); w.Code != 503 {
		t.Errorf("no ffmpeg = %d, want 503", w.Code)
	}
}

func TestWebClientGetsHLSLinks(t *testing.T) {
	var hits int32
	tor := upstream(t, 200, `{"streams":[{"name":"Torrentio\n1080p","title":"X 1080p\n👤 5","infoHash":"`+hashA+`","fileIdx":2,"behaviorHints":{"filename":"X.mkv"}}]}`, &hits, nil)
	cfg := webCfg()
	cfg.TorrentioURL = tor.URL
	h := newAddon(cfg, nopStreamer{}, &fakeTranscoder{dur: 1}).handler()

	ss := streamsOf(t, authGet(h, "http://trr/tok/stream/series/tt1:1:2.json", "pw"))
	if u := ss[0]["url"].(string); u != "http://trr/web/hls/"+hashA+"/2/index.m3u8?ep=S01E02" {
		t.Errorf("web client url = %s", u)
	}
	if nw, _ := ss[0]["behaviorHints"].(map[string]any)["notWebReady"].(bool); nw {
		t.Error("transcoded stream must be web ready")
	}
	for _, p := range []string{"", "nope"} {
		ss = streamsOf(t, authGet(h, "http://trr/tok/stream/series/tt1:1:2.json", p))
		if u := ss[0]["url"].(string); !strings.Contains(u, "/tok/play/"+hashA+"/2/X.mkv") {
			t.Errorf("password %q: url = %s", p, u)
		}
	}
	// without ffmpeg the web app gets direct links too
	h = newAddon(cfg, nopStreamer{}, nil).handler()
	ss = streamsOf(t, authGet(h, "http://trr/tok/stream/series/tt1:1:2.json", "pw"))
	if u := ss[0]["url"].(string); !strings.Contains(u, "/tok/play/") {
		t.Errorf("no ffmpeg: url = %s", u)
	}
}

func TestWebAppRequestsGetHLSWithoutPassword(t *testing.T) {
	var hits int32
	tor := upstream(t, 200, `{"streams":[{"name":"Torrentio\n1080p","title":"X 1080p\n👤 5","infoHash":"`+hashA+`","fileIdx":2,"behaviorHints":{"filename":"X.mkv"}}]}`, &hits, nil)
	cfg := webCfg()
	cfg.TorrentioURL = tor.URL
	h := newAddon(cfg, nopStreamer{}, &fakeTranscoder{dur: 1}).handler()
	for site, wantHLS := range map[string]bool{"same-origin": true, "cross-site": false, "none": false} {
		r := httptest.NewRequest("GET", "http://trr/tok/stream/movie/tt1.json", nil)
		r.Header.Set("Sec-Fetch-Site", site)
		r.RemoteAddr = "192.168.1.9:1"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		u := streamsOf(t, w)[0]["url"].(string)
		if got := strings.Contains(u, "/web/hls/"); got != wantHLS {
			t.Errorf("Sec-Fetch-Site %s: url = %s", site, u)
		}
	}
}

func TestWebMainJSDetectsPlatform(t *testing.T) {
	cfg := webDirCfg(t)
	tv := `window.__NUVIO_PLATFORM__ = "tizen";
window.__NUVIO_TIZEN_ENGINEFS_SERVICE_ENABLED__ = true;
window.__NUVIO_TIZEN_PLUGIN_SERVICE_ENABLED__ = true;
boot();`
	os.WriteFile(filepath.Join(cfg.WebDir, "main.js"), []byte(tv), 0o644)
	w := authGet(NewServer(cfg, nopStreamer{}), "/main.js", "pw")
	want := `window.__NUVIO_PLATFORM__ = ` + platformDetect + `;
window.__NUVIO_TIZEN_ENGINEFS_SERVICE_ENABLED__ = false;
window.__NUVIO_TIZEN_PLUGIN_SERVICE_ENABLED__ = false;
boot();`
	if w.Code != 200 || w.Body.String() != want {
		t.Errorf("main.js = %d\n%s", w.Code, w.Body.String())
	}
	for _, s := range []string{"window.tizen", "webapis.avplay", "PalmSystem", `"browser"`} {
		if !strings.Contains(platformDetect, s) {
			t.Errorf("platform detection does not check %s", s)
		}
	}
}

func TestStreamListsAreNotCached(t *testing.T) {
	w := authGet(NewServer(webCfg(), nopStreamer{}), "/tok/stream/movie/tt9.json", "")
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if v := w.Header().Get("Vary"); !strings.Contains(v, "Sec-Fetch-Site") || !strings.Contains(v, "Authorization") {
		t.Errorf("Vary = %q", v)
	}
}

func TestWebPlayerWaitsLongerToStart(t *testing.T) {
	cfg := webDirCfg(t)
	os.MkdirAll(filepath.Join(cfg.WebDir, "chunks"), 0o755)
	os.WriteFile(filepath.Join(cfg.WebDir, "chunks", "player.js"), []byte(`a?x?s:y?6e4:45e3:18e3:z`), 0o644)
	w := authGet(NewServer(cfg, nopStreamer{}), "/chunks/player.js", "pw")
	if w.Code != 200 || w.Body.String() != `a?x?s:y?6e4:45e3:6e4:z` {
		t.Errorf("player.js = %d %q", w.Code, w.Body.String())
	}
}

func TestHLSSegmentsAreKeptOnDisk(t *testing.T) {
	tr := &fakeTranscoder{dur: 120}
	cfg, a := hlsServer(t, tr)
	path := "/web/hls/" + hashA + "/0/2.ts"
	if w := authGet(a.handler(), path, "pw"); w.Body.String() != "ts 2" {
		t.Fatalf("segment 2 = %q", w.Body.String())
	}
	a.stopHLS()
	// a restarted server finds the encoded segment instead of encoding it again
	tr2 := &fakeTranscoder{dur: 120}
	b := newAddon(cfg, nopStreamer{}, tr2)
	t.Cleanup(b.stopHLS)
	if w := authGet(b.handler(), path, "pw"); w.Code != 200 || w.Body.String() != "ts 2" {
		t.Errorf("cached segment 2 = %d %q", w.Code, w.Body.String())
	}
	// the encoder starts in the background, after the cached segment is served
	runs := func() string {
		tr2.mu.Lock()
		defer tr2.mu.Unlock()
		return strings.Join(tr2.segs, ",")
	}
	for i := 0; i < 200 && runs() == ""; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	// segments 2..4 are on disk, so only the gap after them is encoded, ahead of time
	if got := runs(); got != "5" {
		t.Errorf("runs = %q, want only a prefetch from 5", got)
	}
}

func TestHLSEncoderStopsAtCachedSegments(t *testing.T) {
	tr := &fakeTranscoder{dur: 120}
	_, a := hlsServer(t, tr)
	t.Cleanup(a.stopHLS)
	dir := a.hlsDir(hashA, 0, "", qualities[0])
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "10.ts"), []byte("ts 10"), 0o644)
	if w := authGet(a.handler(), "/web/hls/"+hashA+"/0/8.ts", "pw"); w.Body.String() != "ts 8" {
		t.Fatalf("segment 8 = %q", w.Body.String())
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.stops) == 0 || tr.stops[0] != 10 {
		t.Errorf("stops = %v, want the run to end before cached segment 10", tr.stops)
	}
}

func TestHLSCachePrune(t *testing.T) {
	_, a := hlsServer(t, &fakeTranscoder{})
	dir := a.hlsDir(hashA, 0, "", qualities[0])
	os.MkdirAll(dir, 0o755)
	now := time.Now()
	for i, age := range []time.Duration{3 * time.Hour, 2 * time.Hour, time.Hour} {
		p := filepath.Join(dir, fmt.Sprintf("%d.ts", i))
		os.WriteFile(p, make([]byte, 100), 0o644)
		os.Chtimes(p, now.Add(-age), now.Add(-age))
	}
	stale := filepath.Join(dir, "7.ts.tmp")
	os.WriteFile(stale, []byte("x"), 0o644)
	os.Chtimes(stale, now.Add(-time.Hour), now.Add(-time.Hour))
	old := filepath.Join(filepath.Dir(filepath.Dir(dir)), "1", "x")
	os.MkdirAll(old, 0o755)

	a.pruneHLS(200)
	for p, want := range map[string]bool{"0.ts": false, "1.ts": true, "2.ts": true, "7.ts.tmp": false} {
		if _, err := os.Stat(filepath.Join(dir, p)); (err == nil) != want {
			t.Errorf("%s kept = %v, want %v", p, err == nil, want)
		}
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("segments of an older encoding must be removed")
	}
}
