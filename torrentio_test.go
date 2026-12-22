package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const hashA = "f1fe345b418daa88854f6140243d6471f333b159"
const hashB = "46333111179f4e99e703221536c0c4677c0d5166"

const upstreamBody = `{"streams":[
 {"name":"Torrentio\n4k","title":"Movie\n👤 28","infoHash":"` + hashA + `","fileIdx":1,
  "behaviorHints":{"bingeGroup":"torrentio|4k","filename":"A B#1.mkv"}},
 {"name":"Torrentio\n1080p","title":"Other","infoHash":"` + hashB + `"},
 {"name":"junk","title":"no hash"}
]}`

func upstream(t *testing.T, status int, body string, hits *int32, path *string) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		if path != nil {
			*path = r.URL.Path
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s
}

func streamsOf(t *testing.T, w *httptest.ResponseRecorder) []map[string]any {
	t.Helper()
	if w.Code != 200 {
		t.Fatalf("code %d", w.Code)
	}
	var out struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, w.Body.String())
	}
	if out.Streams == nil {
		t.Fatal("streams must be [] not null")
	}
	return out.Streams
}

func TestRewrite(t *testing.T) {
	var hits int32
	var path string
	up := upstream(t, 200, upstreamBody, &hits, &path)
	cfg := testCfg()
	cfg.TorrentioURL = up.URL
	h := NewServer(cfg, nopStreamer{})
	ss := streamsOf(t, get(h, "http://box:8787/tok/stream/series/tt1:1:2.json", nil))
	if len(ss) != 2 {
		t.Fatalf("got %d streams, want 2 (hash-less dropped)", len(ss))
	}
	if want := "http://box:8787/tok/play/" + hashA + "/1/A%20B%231.mkv"; ss[0]["url"] != want {
		t.Errorf("url0 = %v, want %s", ss[0]["url"], want)
	}
	if _, ok := ss[0]["infoHash"]; ok {
		t.Error("infoHash must be removed")
	}
	if _, ok := ss[0]["fileIdx"]; ok {
		t.Error("fileIdx must be removed")
	}
	if ss[0]["name"] != "Torrentio\n4k" || ss[0]["title"] != "Movie\n👤 28" {
		t.Errorf("name/title changed: %v", ss[0])
	}
	bh := ss[0]["behaviorHints"].(map[string]any)
	if bh["notWebReady"] != true || bh["filename"] != "A B#1.mkv" || bh["bingeGroup"] != "torrentio|4k" {
		t.Errorf("behaviorHints: %v", bh)
	}
	if u := ss[1]["url"].(string); !strings.HasSuffix(u, "/play/"+hashB+"/-1/video?ep=S01E02") {
		t.Errorf("url1 = %s", u)
	}
	if want := "/sort=seeders|qualityfilter=scr,cam/stream/series/tt1:1:2.json"; path != want {
		t.Errorf("upstream path = %s, want %s", path, want)
	}
}

func TestUpstreamFailure(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
	}{{500, "boom"}, {200, "<html>not json"}} {
		var hits int32
		up := upstream(t, c.status, c.body, &hits, nil)
		cfg := testCfg()
		cfg.TorrentioURL = up.URL
		h := NewServer(cfg, nopStreamer{})
		if ss := streamsOf(t, get(h, "/tok/stream/movie/tt9.json", nil)); len(ss) != 0 {
			t.Errorf("want empty, got %v", ss)
		}
		get(h, "/tok/stream/movie/tt9.json", nil)
		if hits != 2 {
			t.Errorf("failures must not be cached: hits=%d", hits)
		}
	}
}

func TestCache(t *testing.T) {
	var hits int32
	up := upstream(t, 200, upstreamBody, &hits, nil)
	cfg := testCfg()
	cfg.TorrentioURL = up.URL
	h := NewServer(cfg, nopStreamer{})
	get(h, "/tok/stream/movie/tt1.json", nil)
	ss := streamsOf(t, get(h, "http://other/tok/stream/movie/tt1.json", nil))
	if hits != 1 {
		t.Errorf("hits = %d, want 1", hits)
	}
	if u := ss[0]["url"].(string); !strings.HasPrefix(u, "http://other/") {
		t.Errorf("cached entry must be rewritten per request: %s", u)
	}
}

func TestBadStreamRequest(t *testing.T) {
	var hits int32
	up := upstream(t, 200, upstreamBody, &hits, nil)
	cfg := testCfg()
	cfg.TorrentioURL = up.URL
	h := NewServer(cfg, nopStreamer{})
	for _, p := range []string{"/tok/stream/tv/tt1.json", "/tok/stream/movie/kitsu:1.json"} {
		if ss := streamsOf(t, get(h, p, nil)); len(ss) != 0 {
			t.Errorf("%s: want empty", p)
		}
	}
	if hits != 0 {
		t.Errorf("unsupported type/id must not hit upstream: %d", hits)
	}
}

func TestSkipRussian(t *testing.T) {
	body := `{"streams":[
 {"name":"T","title":"Dexter Resurrection S01E01 1080p\n👤 510","infoHash":"` + hashA + `"},
 {"name":"T","title":"Декстер: Воскрешение / Dexter: Resurrection 1080p\n👤 198","infoHash":"` + hashB + `"},
 {"name":"T","title":"Dexter.S01E01.720p.avi\n🇬🇧 / 🇷🇺","infoHash":"` + hashB + `"},
 {"name":"T","title":"Dexter S01E01 720p MULTi\n🇬🇧 / 🇫🇷","infoHash":"` + hashC + `"}
]}`
	var hits int32
	up := upstream(t, 200, body, &hits, nil)
	cfg := testCfg()
	cfg.TorrentioURL = up.URL
	ss := streamsOf(t, get(NewServer(cfg, nopStreamer{}), "/tok/stream/series/tt1:1:1.json", nil))
	if len(ss) != 2 {
		t.Fatalf("got %d streams, want 2 (Cyrillic and 🇷🇺 dropped): %v", len(ss), ss)
	}
	for _, s := range ss {
		if strings.Contains(s["title"].(string), "🇷🇺") {
			t.Errorf("russian stream kept: %v", s["title"])
		}
	}
}

func TestRussianInMultiKept(t *testing.T) {
	multi := Stream{"title": "Clayface.2026.2160p.WEB-DL.DV.MULTi.LAT.FRE.ITA.RUS.POR\nMulti Audio / 🇬🇧 / 🇯🇵 / 🇷🇺 / 🇮🇹"}
	if isUnwanted(multi) {
		t.Error("multi-audio release with English must be kept even if Russian is one of its tracks")
	}
	if !isUnwanted(Stream{"title": "Clayface 2026 2160p WEB-DL\n🇬🇧 / 🇷🇺"}) {
		t.Error("English+Russian release without multi-audio must be dropped")
	}
	if !isUnwanted(Stream{"title": "Клэйфейс / Clayface MULTi 2160p"}) {
		t.Error("Cyrillic title must be dropped")
	}
}

func TestSkipFrench(t *testing.T) {
	for _, c := range []struct {
		title string
		skip  bool
	}{
		{"Dexter.Resurrection.S01E01.VOSTFR.FANSUB.DV.2160p.WEB.H265-TyHD", true},
		{"Show.S01E01.SUBFRENCH.1080p.WEB", true},
		{"Show S01E01 FRENCH 1080p WEB", true},
		{"Show.S01E01.TRUEFRENCH.720p", true},
		{"Show S01E01 1080p\n🇫🇷", true},
		{"Show S01E01 MULTi 1080p\n🇬🇧 / 🇫🇷", false},
		{"Show.S01E01.MULTI.VFF.1080p", false},
		{"The French Dispatch 2021 1080p", false}, // title word, not a language tag
		{"Show S01E01 1080p WEB-DL", false},
	} {
		if got := isUnwanted(Stream{"title": c.title}); got != c.skip {
			t.Errorf("isUnwanted(%q) = %v, want %v", c.title, got, c.skip)
		}
	}
}

func TestKeepClayfaceMulti(t *testing.T) {
	s := Stream{"name": "Torrentio\n4k DV | HDR10+", "title": "Clayface.2026.2160p.WEB-DL.DV.HDR10+.MULTi.LAT.FRE.ITA.RUS.POR.HINDI.H265.MP4-BTM\n👤 323 💾 22.1 GB ⚙️ EXT\nMulti Audio / 🇬🇧 / 🇯🇵 / 🇷🇺 / 🇮🇹 / 🇫🇷 / 🇩🇪"}
	if isUnwanted(s) {
		t.Error("multi-audio release must be kept")
	}
}
