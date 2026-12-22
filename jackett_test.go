package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

const hashC = "2063eb09a9e361c61283c6352655346e5c44b06f"
const hashD = "0123456789abcdef0123456789abcdef01234567"

func TestMatchesEpisode(t *testing.T) {
	for _, c := range []struct {
		title string
		want  bool
	}{
		{"Dexter.Resurrection.S01E02.1080p.WEB", true},
		{"Dexter Resurrection S01E01 1080p", false},
		{"Dexter.Resurrection.S01E01-10.1080p.AMZN", true},
		{"Dexter.Resurrection.S01.1080p.WEB", true},
		{"Dexter Resurrection Season 1 Complete 720p", true},
		{"Dexter Resurrection S02 1080p", false},
		{"Game of Thrones S01-S08 COMPLETE", true},
		{"Dexter Resurrection 2025 1080p", false},
	} {
		if got := matchesEpisode(c.title, 1, 2); got != c.want {
			t.Errorf("matchesEpisode(%q, 1, 2) = %v, want %v", c.title, got, c.want)
		}
	}
}

func TestPickFileFor(t *testing.T) {
	paths := []string{"Show/Show.S01E01.mkv", "Show/Show.S01E02.mkv", "Show/sample.mkv", "Show/Show.S01E03.mkv"}
	lengths := []int64{900, 800, 50, 1000}
	if got := pickFileFor(paths, lengths, -1, "S01E02"); got != 1 {
		t.Errorf("episode hint: got %d, want 1", got)
	}
	if got := pickFileFor(paths, lengths, 0, "S01E02"); got != 0 {
		t.Errorf("valid idx wins: got %d, want 0", got)
	}
	if got := pickFileFor(paths, lengths, -1, ""); got != 3 {
		t.Errorf("no hint: got %d, want largest 3", got)
	}
	if got := pickFileFor(paths, lengths, -1, "S02E01"); got != 3 {
		t.Errorf("unmatched hint: got %d, want largest 3", got)
	}
}

func TestHashFromMagnet(t *testing.T) {
	if got := hashFromResult(jackettResult{InfoHash: strings.ToUpper(hashC)}); got != hashC {
		t.Errorf("hex InfoHash: %q", got)
	}
	if got := hashFromResult(jackettResult{MagnetUri: "magnet:?xt=urn:btih:" + hashD + "&dn=x"}); got != hashD {
		t.Errorf("hex magnet: %q", got)
	}
	// base32 form of hashC
	if got := hashFromResult(jackettResult{MagnetUri: "magnet:?xt=urn:btih:EBR6WCNJ4NQ4MEUDYY2SMVJUNZOEJMDP&dn=x"}); got != hashC {
		t.Errorf("base32 magnet: %q", got)
	}
	if got := hashFromResult(jackettResult{Link: "http://x/dl.torrent"}); got != "" {
		t.Errorf("no hash: %q", got)
	}
}

// fakeJackett serves Cinemeta meta and Jackett results; it records queries.
func fakeJackett(t *testing.T, results string) (*httptest.Server, *[]url.Values) {
	var mu sync.Mutex
	var qs []url.Values
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/meta/series/tt33043892.json"):
			w.Write([]byte(`{"meta":{"name":"Dexter: Resurrection","year":"2025–"}}`))
		case strings.HasPrefix(r.URL.Path, "/meta/movie/tt0032138.json"):
			w.Write([]byte(`{"meta":{"name":"The Wizard of Oz","releaseInfo":"1939"}}`))
		case r.URL.Path == "/api/v2.0/indexers/all/results":
			mu.Lock()
			qs = append(qs, r.URL.Query())
			mu.Unlock()
			w.Write([]byte(results))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s, &qs
}

var jackettBody = `{"Results":[
 {"Title":"Dexter.Resurrection.S01E02.1080p.WEB.H264","Seeders":40,"Size":2147483648,"InfoHash":"` + hashC + `","Tracker":"TheRARBG"},
 {"Title":"Dexter Resurrection S01 COMPLETE 720p","Seeders":12,"Size":5368709120,"MagnetUri":"magnet:?xt=urn:btih:` + hashD + `","Tracker":"Knaben"},
 {"Title":"Dexter Resurrection S01E05 1080p","Seeders":99,"Size":1,"InfoHash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Tracker":"TPB"},
 {"Title":"Dexter New Blood S01E02 1080p","Seeders":99,"Size":1,"InfoHash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","Tracker":"TPB"},
 {"Title":"Dexter Resurrection S01E02 1080p","Seeders":5,"Size":1,"Link":"http://x/a.torrent","Tracker":"LimeTorrents"},
 {"Title":"Dexter.Resurrection.S01E02.1080p.dup","Seeders":3,"Size":1,"InfoHash":"` + strings.ToUpper(hashA) + `","Tracker":"TPB"}
]}`

func TestJackettSource(t *testing.T) {
	js, qs := fakeJackett(t, jackettBody)
	var hits int32
	tor := upstream(t, 200, `{"streams":[]}`, &hits, nil) // Torrentio has nothing, so Jackett is asked
	cfg := testCfg()
	cfg.TorrentioURL = tor.URL
	cfg.JackettURL = js.URL
	cfg.JackettKey = "k"
	cfg.CinemetaURL = js.URL
	ss := streamsOf(t, get(NewServer(cfg, nopStreamer{}), "http://box/tok/stream/series/tt33043892:1:2.json", nil))

	got := map[string]Stream{}
	for _, s := range ss {
		u := s["url"].(string)
		got[strings.Split(strings.Split(u, "/play/")[1], "/")[0]] = s
	}
	if len(ss) != 3 {
		t.Fatalf("want 3 streams from Jackett, got %d: %v", len(ss), titles(ss))
	}
	c := got[hashC]
	if c == nil {
		t.Fatal("exact episode result missing")
	}
	if title := c["title"].(string); !strings.Contains(title, "👤 40") || !strings.Contains(title, "2.00 GB") || !strings.Contains(title, "TheRARBG") {
		t.Errorf("jackett title: %q", title)
	}
	if !strings.HasPrefix(c["name"].(string), "Jackett") {
		t.Errorf("jackett name: %q", c["name"])
	}
	if u := got[hashD]["url"].(string); !strings.HasSuffix(u, "/-1/video?ep=S01E02") {
		t.Errorf("season pack url must carry the episode hint: %s", u)
	}
	if len(*qs) == 0 || (*qs)[0].Get("apikey") != "k" {
		t.Fatalf("jackett not queried with the api key: %v", *qs)
	}
	var queries []string
	for _, q := range *qs {
		queries = append(queries, q.Get("Query"))
		if q.Get("Category[]") != "5000" {
			t.Errorf("series must search TV category: %v", q)
		}
	}
	if !contains(queries, "Dexter Resurrection S01E02") || !contains(queries, "Dexter Resurrection S01") {
		t.Errorf("queries = %q", queries)
	}
}

func TestJackettMovieNeedsYear(t *testing.T) {
	js, qs := fakeJackett(t, `{"Results":[
 {"Title":"The Wizard of Oz 1939 1080p BluRay","Seeders":10,"Size":1,"InfoHash":"`+hashC+`","Tracker":"YTS"},
 {"Title":"The Wizard of Oz 1982 720p","Seeders":50,"Size":1,"InfoHash":"`+hashD+`","Tracker":"TPB"}
]}`)
	var hits int32
	tor := upstream(t, 500, "", &hits, nil)
	cfg := testCfg()
	cfg.TorrentioURL = tor.URL
	cfg.JackettURL, cfg.JackettKey, cfg.CinemetaURL = js.URL, "k", js.URL
	ss := streamsOf(t, get(NewServer(cfg, nopStreamer{}), "/tok/stream/movie/tt0032138.json", nil))
	if len(ss) != 1 || !strings.Contains(ss[0]["title"].(string), "1939") {
		t.Errorf("want only the 1939 release, got %q", titles(ss))
	}
	if q := (*qs)[0]; q.Get("Query") != "The Wizard of Oz 1939" || q.Get("Category[]") != "2000" {
		t.Errorf("movie query: %v", q)
	}
}

func TestJackettDisabledWithoutKey(t *testing.T) {
	js, qs := fakeJackett(t, jackettBody)
	var hits int32
	tor := upstream(t, 200, `{"streams":[]}`, &hits, nil)
	cfg := testCfg()
	cfg.TorrentioURL, cfg.JackettURL, cfg.CinemetaURL = tor.URL, js.URL, js.URL
	get(NewServer(cfg, nopStreamer{}), "/tok/stream/series/tt33043892:1:2.json", nil)
	if len(*qs) != 0 {
		t.Errorf("jackett queried without a key")
	}
}

type cachedStreamer struct {
	nopStreamer
	hash string
}

func (c cachedStreamer) Cached(hash string, idx int, ep string) bool { return hash == c.hash }

func TestLocalFirst(t *testing.T) {
	var hits int32
	tor := upstream(t, 200, `{"streams":[
 {"name":"Torrentio\n1080p","title":"Popular\n👤 900","infoHash":"`+hashA+`"},
 {"name":"Torrentio\n1080p","title":"Second\n👤 500","infoHash":"`+hashC+`"},
 {"name":"Torrentio\n1080p","title":"Already here\n👤 2","infoHash":"`+hashB+`"}
]}`, &hits, nil)
	cfg := testCfg()
	cfg.TorrentioURL = tor.URL
	ss := streamsOf(t, get(NewServer(cfg, cachedStreamer{hash: hashB}), "/tok/stream/movie/tt1.json", nil))
	if len(ss) != 2 {
		t.Fatalf("want 2 (top 2 of 1080p), got %q", titles(ss))
	}
	if ss[0]["title"] != "Already here\n👤 2" || !strings.HasPrefix(ss[0]["name"].(string), "⚡ Local") {
		t.Errorf("cached release must come first and be marked: %v", ss[0])
	}
	if ss[1]["title"] != "Popular\n👤 900" {
		t.Errorf("second slot: %v", ss[1]["title"])
	}
	for _, s := range ss {
		if _, ok := s["_local"]; ok {
			t.Error("internal key leaked into output")
		}
	}
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func TestJackettErrorsHideTheKey(t *testing.T) {
	cfg := testCfg()
	cfg.JackettURL = "http://127.0.0.1:1" // nothing listens
	cfg.JackettKey = "secretkey123"
	_, err := newJackett(cfg).search(context.Background(), "The Odyssey 2026", "2000")
	if err == nil || strings.Contains(err.Error(), "secretkey123") {
		t.Errorf("error = %v", err)
	}
}

// Jackett is slow, so it is only a fallback for when Torrentio finds nothing usable.
func TestJackettOnlyWhenTorrentioHasNothing(t *testing.T) {
	for body, wantJackett := range map[string]bool{
		`{"streams":[{"name":"Torrentio\n1080p","title":"Good\n👤 7","infoHash":"` + hashA + `"}]}`:         false,
		`{"streams":[{"name":"Torrentio\n1080p","title":"Плохой релиз\n👤 7","infoHash":"` + hashA + `"}]}`: true,
		`{"streams":[]}`: true,
	} {
		js, qs := fakeJackett(t, jackettBody)
		var hits int32
		tor := upstream(t, 200, body, &hits, nil)
		cfg := testCfg()
		cfg.TorrentioURL, cfg.JackettURL, cfg.JackettKey, cfg.CinemetaURL = tor.URL, js.URL, "k", js.URL
		ss := streamsOf(t, get(NewServer(cfg, nopStreamer{}), "/tok/stream/series/tt33043892:1:2.json", nil))
		if asked := len(*qs) > 0; asked != wantJackett || len(ss) == 0 {
			t.Errorf("torrentio %s: jackett asked %v, %d streams", body, asked, len(ss))
		}
	}
}
