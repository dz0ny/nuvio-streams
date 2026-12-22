package main

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"golang.org/x/time/rate"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func TestPickFile(t *testing.T) {
	l := []int64{10, 99, 5}
	for idx, want := range map[int]int{1: 1, -1: 1, 7: 1, 0: 0, 2: 2} {
		if got := pickFile(l, idx); got != want {
			t.Errorf("pickFile(%d) = %d, want %d", idx, got, want)
		}
	}
}

func TestEvictOrder(t *testing.T) {
	now := time.Now()
	es := []entry{
		{hash: "new", size: 40, used: now},
		{hash: "old", size: 40, used: now.Add(-3 * time.Hour)},
		{hash: "busy", size: 40, used: now.Add(-9 * time.Hour), active: true},
		{hash: "mid", size: 40, used: now.Add(-2 * time.Hour)},
	}
	if got := evict(es, 100); !reflect.DeepEqual(got, []string{"old", "mid"}) {
		t.Errorf("evict = %v", got)
	}
	if got := evict(es, 160); len(got) != 0 {
		t.Errorf("under limit must evict nothing: %v", got)
	}
	if got := evict(es, 0); !reflect.DeepEqual(got, []string{"old", "mid", "new"}) {
		t.Errorf("active torrents are never evicted: %v", got)
	}
}

func TestPlayBadRef(t *testing.T) {
	h := NewServer(testCfg(), nopStreamer{})
	for _, p := range []string{"/tok/play/xyz/0/a.mkv", "/tok/play/" + hashA + "/x/a.mkv"} {
		if c := get(h, p, nil).Code; c != 400 {
			t.Errorf("%s: %d, want 400", p, c)
		}
	}
	if c := get(h, "/tok/play/"+hashA+"/0/a%2Fb%3F.mkv", nil).Code; c != 204 {
		t.Errorf("odd filename must reach the streamer: %d", c)
	}
}

func localClientConfig(dir string) *torrent.ClientConfig {
	c := torrent.NewDefaultClientConfig()
	c.DataDir = dir
	c.ListenPort = 0
	c.ListenHost = func(string) string { return "127.0.0.1" }
	c.NoDHT = true
	c.DisableTrackers = true
	c.DisableIPv6 = true
	c.NoDefaultPortForwarding = true
	c.DisablePEX = true
	return c
}

// seed creates a torrent with two files (small.txt, big.mkv) and returns a
// client seeding it, its infohash and the content of big.mkv.
func seed(t *testing.T) (*torrent.Client, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "pack")
	os.MkdirAll(root, 0o755)
	big := make([]byte, 4<<20)
	rand.Read(big)
	os.WriteFile(filepath.Join(root, "big.mkv"), big, 0o644)
	os.WriteFile(filepath.Join(root, "small.txt"), []byte("hello"), 0o644)
	info := metainfo.Info{PieceLength: 256 << 10}
	if err := info.BuildFromFilePath(root); err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info)}
	cfg := localClientConfig(dir)
	cfg.Seed = true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	tt, err := cl.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	tt.VerifyData()
	return cl, mi.HashInfoBytes().HexString(), big
}

func TestPlayRanges(t *testing.T) {
	seeder, hash, big := seed(t)
	cfg := testCfg()
	cfg.DataDir = t.TempDir()
	cfg.Idle = time.Minute
	cfg.CacheBytes = 1 << 30
	s, err := newStreamer(cfg, localClientConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.trackers = nil
	s.onAdd = func(tt *torrent.Torrent) { tt.AddClientPeer(seeder) }
	srv := httptest.NewServer(NewServer(cfg, s))
	t.Cleanup(srv.Close)

	// files sort as big.mkv(0), small.txt(1); -1 must pick the largest.
	for _, idx := range []int{0, -1} {
		u := fmt.Sprintf("%s/tok/play/%s/%d/big.mkv", srv.URL, hash, idx)
		resp, err := http.Head(u)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 || resp.ContentLength != int64(len(big)) || resp.Header.Get("Accept-Ranges") != "bytes" {
			t.Fatalf("HEAD idx %d: %d len=%d ranges=%q", idx, resp.StatusCode, resp.ContentLength, resp.Header.Get("Accept-Ranges"))
		}
		if ct := resp.Header.Get("Content-Type"); ct != "video/x-matroska" {
			t.Errorf("content type %q", ct)
		}
		for _, c := range []struct {
			rng        string
			start, end int
		}{
			{"bytes=0-99", 0, 100},
			{"bytes=2000000-2000099", 2000000, 2000100},
			{"bytes=-100", len(big) - 100, len(big)},
		} {
			req, _ := http.NewRequest("GET", u, nil)
			req.Header.Set("Range", c.rng)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 206 {
				t.Fatalf("%s: status %d", c.rng, resp.StatusCode)
			}
			if !bytes.Equal(got, big[c.start:c.end]) {
				t.Errorf("%s: content mismatch (%d bytes)", c.rng, len(got))
			}
		}
	}
	// whole file
	resp, err := http.Get(fmt.Sprintf("%s/tok/play/%s/0/big.mkv", srv.URL, hash))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, big) {
		t.Errorf("full download mismatch: %d bytes", len(got))
	}
	if !s.Cached(hash, 0, "") || !s.Cached(hash, -1, "") {
		t.Error("fully downloaded file must report as cached")
	}
	if s.Cached(hash, 1, "") {
		t.Error("small.txt was never read, must not report as cached")
	}
	if s.Cached(hashA, 0, "") {
		t.Error("unknown torrent must not report as cached")
	}

	// idle torrents are dropped and their data evicted when over the cap.
	s.cfg.Idle = 0
	s.cfg.CacheBytes = 1
	s.sweep()
	if n := len(s.client.Torrents()); n != 0 {
		t.Errorf("%d torrents still loaded after sweep", n)
	}
	// data of a torrent dropped in this pass survives until the next one,
	// so late writes can't outlive the eviction.
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "torrents", hash)); err != nil {
		t.Errorf("data evicted in the same pass as the drop: %v", err)
	}
	if !s.Cached(hash, 0, "") {
		t.Error("cache state must survive dropping the torrent")
	}
	s.sweep()
	if s.Cached(hash, 0, "") {
		t.Error("evicted data must not report as cached")
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "torrents", hash)); !os.IsNotExist(err) {
		t.Errorf("data not evicted: %v", err)
	}
	// and it plays again after eviction (completion state must be forgotten)
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/tok/play/%s/0/big.mkv", srv.URL, hash), nil)
	req.Header.Set("Range", "bytes=1000-1099")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || !bytes.Equal(got, big[1000:1100]) {
		t.Errorf("replay after eviction: status %d, %d bytes", resp.StatusCode, len(got))
	}
}

func TestPlayNoPeers(t *testing.T) {
	cfg := testCfg()
	cfg.DataDir = t.TempDir()
	s, err := newStreamer(cfg, localClientConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.trackers = nil
	s.infoTimeout = 300 * time.Millisecond
	w := get(NewServer(cfg, s), "/tok/play/"+hashA+"/0/a.mkv", nil)
	if w.Code != http.StatusGatewayTimeout {
		t.Errorf("code %d, want 504", w.Code)
	}
	// kept so a player retry resumes peer discovery instead of restarting it
	if n := len(s.client.Torrents()); n != 1 {
		t.Errorf("torrent must stay loaded after a metadata timeout, %d loaded", n)
	}
	s.cfg.Idle = 0
	s.sweep()
	if n := len(s.client.Torrents()); n != 0 {
		t.Errorf("idle sweep must drop it, %d loaded", n)
	}
}

func TestStatusAndDelete(t *testing.T) {
	seeder, hash, big := seed(t)
	cfg := testCfg()
	cfg.DataDir = t.TempDir()
	cfg.Idle = time.Minute
	cfg.CacheBytes = 1 << 30
	s, err := newStreamer(cfg, localClientConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.trackers = nil
	s.onAdd = func(tt *torrent.Torrent) { tt.AddClientPeer(seeder) }
	if w := get(NewServer(cfg, s), "/tok/play/"+hash+"/0/big.mkv", nil); w.Code != 200 || w.Body.Len() != len(big) {
		t.Fatalf("play = %d, %d bytes", w.Code, w.Body.Len())
	}
	st := s.Status()
	if len(st) != 1 {
		t.Fatalf("status = %+v", st)
	}
	e := st[0]
	if e.Hash != hash || e.Name != "pack" || !e.Active || e.Readers != 0 || e.Size != int64(len(big)) || e.Done != int64(len(big)) || e.OnDisk < int64(len(big)) {
		t.Errorf("status entry = %+v", e)
	}
	if err := s.Delete(hash); err != nil {
		t.Fatal(err)
	}
	if st := s.Status(); len(st) != 0 {
		t.Errorf("after delete status = %+v", st)
	}
	if _, err := os.Stat(filepath.Join(s.dir, hash)); !os.IsNotExist(err) {
		t.Errorf("data still on disk: %v", err)
	}
	if s.Cached(hash, 0, "") || len(s.client.Torrents()) != 0 {
		t.Error("deleted torrent must be forgotten and unloaded")
	}
	// a torrent that was dropped keeps showing from what it left on disk
	if w := get(NewServer(cfg, s), "/tok/play/"+hash+"/0/big.mkv", nil); w.Code != 200 {
		t.Fatalf("replay = %d", w.Code)
	}
	s.cfg.Idle = 0
	s.sweep()
	if st := s.Status(); len(st) != 1 || st[0].Active || st[0].Name != "big.mkv" || st[0].Done != int64(len(big)) {
		t.Errorf("cached-only status = %+v", st)
	}
}

// A restarted client re-checks data already on disk and counts it as missing
// until then; that must not erase what was recorded.
func TestKeepDone(t *testing.T) {
	prev := &diskState{Files: []fileState{{Path: "a/b.mkv", Length: 100, Done: 90}, {Path: "a/c.txt", Length: 5, Done: 5}}}
	cur := &diskState{Files: []fileState{{Path: "a/b.mkv", Length: 100, Done: 10}, {Path: "a/c.txt", Length: 5, Done: 5}}}
	keepDone(prev, cur)
	if cur.Files[0].Done != 90 || cur.Files[1].Done != 5 {
		t.Errorf("merged = %+v", cur.Files)
	}
	other := &diskState{Files: []fileState{{Path: "x.mkv", Length: 100, Done: 0}}}
	keepDone(prev, other)
	if other.Files[0].Done != 0 {
		t.Error("progress of another file must not be borrowed")
	}
	keepDone(nil, cur) // no record yet
}

func TestCloseSavesProgress(t *testing.T) {
	seeder, hash, big := seed(t)
	cfg := testCfg()
	cfg.DataDir = t.TempDir()
	cfg.Idle = time.Minute
	cfg.CacheBytes = 1 << 30
	s, err := newStreamer(cfg, localClientConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	s.trackers = nil
	s.onAdd = func(tt *torrent.Torrent) { tt.AddClientPeer(seeder) }
	if w := get(NewServer(cfg, s), "/tok/play/"+hash+"/0/big.mkv", nil); w.Code != 200 {
		t.Fatalf("play = %d", w.Code)
	}
	os.Remove(filepath.Join(s.dir, hash+".json"))
	s.Close()
	b, err := os.ReadFile(filepath.Join(s.dir, hash+".json"))
	if err != nil || !strings.Contains(string(b), fmt.Sprintf(`"done":%d`, len(big))) {
		t.Errorf("state after close = %s %v", b, err)
	}
}

func TestPreload(t *testing.T) {
	seeder, hash, big := seed(t)
	cfg := testCfg()
	cfg.DataDir = t.TempDir()
	cfg.CacheBytes = 1 << 30
	s, err := newStreamer(cfg, localClientConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.trackers = nil
	s.onAdd = func(tt *torrent.Torrent) { tt.AddClientPeer(seeder) }
	s.Preload(hash)
	s.cfg.Idle = 0
	s.sweep() // nobody is reading, but it is preloading
	if len(s.client.Torrents()) != 1 {
		t.Fatal("a preloading torrent must stay loaded")
	}
	deadline := time.Now().Add(20 * time.Second)
	// not Cached: that is already true at 95%
	for st := s.Status(); len(st) != 1 || st[0].Done != int64(len(big)); st = s.Status() {
		if time.Now().After(deadline) {
			t.Fatalf("preload did not finish: %+v", st)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if st := s.Status(); len(st) != 1 || st[0].Done != int64(len(big)) {
		t.Errorf("status = %+v", st)
	}
	s.sweep()
	if len(s.client.Torrents()) != 0 {
		t.Error("a finished preload is dropped like any idle torrent")
	}
}

// A torrent's file list is kept on disk, so after a restart a cached
// torrent starts without waiting for peers to send it again.
func TestInfoSurvivesRestart(t *testing.T) {
	seeder, hash, big := seed(t)
	cfg := testCfg()
	cfg.DataDir = t.TempDir()
	cfg.Idle = time.Minute
	cfg.CacheBytes = 1 << 30
	s, err := newStreamer(cfg, localClientConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	s.trackers = nil
	s.onAdd = func(tt *torrent.Torrent) { tt.AddClientPeer(seeder) }
	if w := get(NewServer(cfg, s), "/tok/play/"+hash+"/0/big.mkv", nil); w.Code != 200 {
		t.Fatalf("play = %d", w.Code)
	}
	s.Close()

	s2, err := newStreamer(cfg, localClientConfig(""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s2.Close)
	s2.trackers = nil // no peers at all now
	s2.infoTimeout = 300 * time.Millisecond
	srv := httptest.NewServer(NewServer(cfg, s2))
	t.Cleanup(srv.Close)
	resp, err := http.Head(srv.URL + "/tok/play/" + hash + "/0/big.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.ContentLength != int64(len(big)) {
		t.Errorf("HEAD after restart = %d len %d", resp.StatusCode, resp.ContentLength)
	}
	if err := s2.Delete(hash); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s2.dir, hash+".info")); !os.IsNotExist(err) {
		t.Error("delete must remove the saved file list")
	}
}

func TestUploadLimit(t *testing.T) {
	cfg := testCfg()
	cfg.UploadBytes = 256 << 10
	cc := clientConfig(cfg)
	if cc.UploadRateLimiter == nil || cc.UploadRateLimiter.Limit() != 256<<10 {
		t.Errorf("upload limiter = %v", cc.UploadRateLimiter)
	}
	cfg.UploadBytes = 0 // unlimited
	if l := clientConfig(cfg).UploadRateLimiter; l != nil && l.Limit() != rate.Inf {
		t.Errorf("unlimited upload got limit %v", l.Limit())
	}
}
