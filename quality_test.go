package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMasterPlaylist(t *testing.T) {
	want := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=6600000,AVERAGE-BANDWIDTH=5500000,RESOLUTION=1920x800\nindex.m3u8?q=1080&ep=S01E02\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=3500000,AVERAGE-BANDWIDTH=2800000,RESOLUTION=1280x532\nindex.m3u8?q=720&ep=S01E02\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1700000,AVERAGE-BANDWIDTH=1250000,RESOLUTION=854x354\nindex.m3u8?q=480&ep=S01E02\n"
	if got := masterPlaylist(3840, 1600, "S01E02"); got != want {
		t.Errorf("got\n%s", got)
	}
	for _, c := range []struct{ w, h, n int }{{0, 0, 3}, {1920, 800, 3}, {1280, 720, 2}, {720, 576, 2}, {640, 360, 1}} {
		if n := len(qualitiesFor(c.w, c.h)); n != c.n {
			t.Errorf("%dx%d: %d qualities, want %d", c.w, c.h, n, c.n)
		}
	}
}

func TestOnlyPlayersAwayChooseAQuality(t *testing.T) {
	g := newRig(t)
	t.Cleanup(g.a.stopHLS)
	g.file(1, "movie/tt1", hevc4K)
	get := func(file, cf, ua string) string {
		r := httptest.NewRequest("GET", "/tok/hls/"+hashN(1)+"/0/"+file, nil)
		r.RemoteAddr = "192.168.1.9:1"
		r.Header.Set("User-Agent", ua)
		if cf != "" {
			r.Header.Set("Cf-Connecting-Ip", cf)
		}
		w := httptest.NewRecorder()
		g.h.ServeHTTP(w, r)
		return w.Body.String()
	}
	const out = "198.51.100.1"
	for _, c := range []struct {
		cf, ua string
		master bool
	}{{out, tvUA, true}, {"", tvUA, false}, {out, "Lavf/60.1", false}, {out, "mpv 0.38", false}} {
		if b := get("index.m3u8", c.cf, c.ua); strings.Contains(b, "STREAM-INF") != c.master || strings.Contains(b, "0.ts?v=") == c.master {
			t.Errorf("%+v:\n%s", c, b)
		}
	}
	if b := get("index.m3u8?q=720", out, tvUA); !strings.Contains(b, "\n3.ts?v="+segmentVersion+"&q=720\n") {
		t.Errorf("720p playlist:\n%s", b)
	}
	// each quality has its own segments
	for _, q := range []string{"1.ts", "1.ts?q=720", "1.ts?q=480"} {
		if b := get(q, out, tvUA); b != "ts 1" {
			t.Errorf("%s = %q", q, b)
		}
	}
	for _, q := range qualities {
		if !haveSeg(g.a.hlsDir(hashN(1), 0, "", q), 1) {
			t.Errorf("no %dp segment", q.Height)
		}
	}
	g.a.dropHLS(hashN(1))
	for _, q := range qualities {
		if haveSeg(g.a.hlsDir(hashN(1), 0, "", q), 1) {
			t.Errorf("%dp segment not deleted", q.Height)
		}
	}
}

func TestEncoderOfTheOldQualityStops(t *testing.T) {
	_, a := hlsServer(t, &fakeTranscoder{})
	now := time.Now()
	run := func(video string, idle time.Duration) *hlsRun {
		return &hlsRun{video: video, last: now.Add(-idle), cancel: func() {}}
	}
	a.runs = map[string]*hlsRun{
		"a/1080p": run("a", 30*time.Second), "a/720p": run("a", 0), // switched down
		"b/1080p": run("b", 30*time.Second), // paused
		"c/1080p": run("c", 3*time.Minute),
		"d/1080p": run("d", 15*time.Second), "d/720p": run("d", 0), // two viewers
	}
	a.stopIdleHLS(now)
	for k, want := range map[string]bool{"a/1080p": false, "a/720p": true, "b/1080p": true, "c/1080p": false, "d/1080p": true, "d/720p": true} {
		if (a.runs[k] != nil) != want {
			t.Errorf("%s running = %v, want %v", k, !want, want)
		}
	}
}
