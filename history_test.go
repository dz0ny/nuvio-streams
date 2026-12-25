package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWatchHistory(t *testing.T) {
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"meta":{"name":"The Boys","year":"2019-"}}`))
	}))
	t.Cleanup(meta.Close)
	g := newRig(t)
	t.Cleanup(g.a.stopHLS)
	g.a.titles.cinemeta = meta.URL
	g.file(1, "series/tt1:1:2", hevc4K)
	g.file(2, "", h264) // listed before a restart: title unknown
	g.file(3, "", h264)

	for i := 0; i < 5; i++ { // two minutes of the original at home
		g.play(1, tv)
		g.now = g.now.Add(30 * time.Second)
	}
	g.play(3, tv) // only tried
	seg := func(n string) {
		r := httptest.NewRequest("GET", "/tok/hls/"+hashN(2)+"/0/"+n+".ts?q=720", nil)
		r.Header.Set("Cf-Connecting-Ip", "198.51.100.1")
		r.Header.Set("User-Agent", "iPhone")
		g.h.ServeHTTP(httptest.NewRecorder(), r)
	}
	seg("0")
	g.now = g.now.Add(50 * time.Second)
	seg("1")
	g.now = g.now.Add(20 * time.Minute) // a pause counts as a minute at most
	seg("2")

	var l []watch
	for i := 0; i < 200; i++ {
		if l = g.a.history.recent(); len(l) == 2 && l[1].Title == "The Boys S01E02" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(l) != 2 || l[1].Title != "The Boys S01E02" || l[1].Active != 2*time.Minute || l[1].What != "original, 4K H.265 10-bit" ||
		l[0].Active != 110*time.Second || l[0].What != "H.264 720p, converted from H.264" {
		t.Fatalf("history = %+v", l)
	}
	rows := g.a.watchRows(map[string]string{hashN(2): "Torrent.Name"})
	if rows[0].Title != "Torrent.Name" || !rows[0].Now || rows[1].Now || rows[1].For != "2 min" {
		t.Errorf("rows = %+v", rows)
	}
	body := authGet(g.h, "/status", "pw").Body.String()
	for _, s := range []string{"Watched", "The Boys S01E02", "iPhone away (198.51.100.1)", "watching now", "720p, converted"} {
		if !strings.Contains(body, s) {
			t.Errorf("status page misses %q", s)
		}
	}
	// it outlives a restart, and the next evening is an entry of its own
	h := newHistory(g.a.cfg.DataDir)
	if l := h.recent(); len(l) != 2 {
		t.Fatalf("after a restart: %+v", l)
	}
	g.now = g.now.Add(24 * time.Hour)
	g.play(1, tv)
	g.now = g.now.Add(time.Minute)
	g.play(1, tv)
	if l := g.a.history.recent(); len(l) != 3 {
		t.Errorf("next day: %+v", l)
	}
}

func TestHistoryKeepsTheLatest(t *testing.T) {
	h := newHistory("")
	now := time.Unix(1e9, 0)
	for i := 0; i < watchKeep+50; i++ {
		h.took(now, watch{Device: "d", Hash: hashN(i)})
		now = now.Add(time.Minute)
		h.took(now, watch{Device: "d", Hash: hashN(i)})
	}
	if len(h.list) != watchKeep || len(h.recent()) != watchShow || h.recent()[0].Hash != hashN(watchKeep+49) {
		t.Errorf("%d kept, %d listed", len(h.list), len(h.recent()))
	}
	if s := spell(125 * time.Minute); s != "2 h 5 min" {
		t.Errorf("spell = %q", s)
	}
}
