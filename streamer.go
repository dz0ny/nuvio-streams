package main

import (
	"encoding/json"
	"errors"
	"golang.org/x/time/rate"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// readahead is how far past the player's position pieces are fetched first.
const readahead = 128 << 20

var defaultTrackers = [][]string{
	{"udp://tracker.opentrackr.org:1337/announce"},
	{"udp://open.demonii.com:1337/announce"},
	{"udp://open.stealth.si:80/announce"},
	{"udp://tracker.torrent.eu.org:451/announce"},
	{"udp://exodus.desync.com:6969/announce"},
	{"udp://explodie.org:6969/announce"},
	{"http://tracker.opentrackr.org:1337/announce"},
}

var contentTypes = map[string]string{
	".mkv": "video/x-matroska", ".mp4": "video/mp4", ".m4v": "video/mp4",
	".webm": "video/webm", ".avi": "video/x-msvideo", ".mov": "video/quicktime",
	".ts": "video/mp2t", ".m2ts": "video/mp2t", ".wmv": "video/x-ms-wmv",
}

// completion keeps piece state in memory, per torrent, so that evicting a
// torrent's data can also forget which of its pieces were complete.
type completion struct {
	mu sync.Mutex
	m  map[metainfo.Hash]map[int]bool
}

func (c *completion) Get(pk metainfo.PieceKey) (storage.Completion, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[pk.InfoHash][pk.Index]
	return storage.Completion{Ok: ok, Complete: v}, nil
}

func (c *completion) Set(pk metainfo.PieceKey, complete g.Option[bool]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !complete.Ok {
		delete(c.m[pk.InfoHash], pk.Index)
		return nil
	}
	if c.m[pk.InfoHash] == nil {
		c.m[pk.InfoHash] = map[int]bool{}
	}
	c.m[pk.InfoHash][pk.Index] = complete.Value
	return nil
}

func (c *completion) Close() error { return nil }

func (c *completion) forget(h metainfo.Hash) {
	c.mu.Lock()
	delete(c.m, h)
	c.mu.Unlock()
}

type live struct {
	t            *torrent.Torrent
	readers      int
	used         time.Time
	preloadUntil time.Time // keep loaded until the main file is complete
	// last download sample, for the speed on the status page
	sampleAt    time.Time
	sampleBytes int64
}

// TorrentInfo is one torrent on the status page. Size and Done describe
// its main (largest) file.
type TorrentInfo struct {
	Hash, Name string
	Active     bool // loaded in the torrent client
	Preloading bool
	Readers    int // open play requests
	Peers      int
	Speed      int64 // bytes per second since the previous Status call
	Size, Done int64
	OnDisk     int64
	Used       time.Time
}

type TorrentStreamer struct {
	cfg         Config
	client      *torrent.Client
	store       storage.ClientImplCloser
	done        *completion
	dir         string
	trackers    [][]string
	infoTimeout time.Duration
	onAdd       func(*torrent.Torrent) // test hook

	mu    sync.Mutex
	live  map[string]*live
	state map[string]*diskState // what is on disk, per torrent; persisted as <hash>.json
	stop  chan struct{}
}

// diskState records how much of each file of a torrent is on disk, so
// "already downloaded" survives dropping the torrent and restarts.
type diskState struct {
	Files []fileState `json:"files"`
}

type fileState struct {
	Path   string `json:"path"`
	Length int64  `json:"length"`
	Done   int64  `json:"done"`
}

// clientConfig is the torrent client's configuration for cfg.
func clientConfig(cfg Config) *torrent.ClientConfig {
	cc := torrent.NewDefaultClientConfig()
	cc.ListenPort = cfg.TorrentPort
	cc.EstablishedConnsPerTorrent = 80
	if cfg.UploadBytes > 0 {
		cc.UploadRateLimiter = rate.NewLimiter(rate.Limit(cfg.UploadBytes), max(cfg.UploadBytes, 64<<10))
	}
	return cc
}

func NewTorrentStreamer(cfg Config) (*TorrentStreamer, error) {
	s, err := newStreamer(cfg, clientConfig(cfg))
	if err != nil {
		return nil, err
	}
	go s.janitor()
	return s, nil
}

func newStreamer(cfg Config, cc *torrent.ClientConfig) (*TorrentStreamer, error) {
	dir := filepath.Join(cfg.DataDir, "torrents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	done := &completion{m: map[metainfo.Hash]map[int]bool{}}
	store := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: dir,
		TorrentDirMaker: func(base string, _ *metainfo.Info, h metainfo.Hash) string {
			return filepath.Join(base, h.HexString())
		},
		PieceCompletion: done,
		UsePartFiles:    g.Some(false),
		// Evicted files are removed from under the client; never mmap them.
		DisableMmap: true,
	})
	cc.DataDir = dir
	cc.DefaultStorage = store
	cc.Seed = false
	client, err := torrent.NewClient(cc)
	if err != nil {
		store.Close()
		return nil, err
	}
	return &TorrentStreamer{
		cfg: cfg, client: client, store: store, done: done, dir: dir,
		trackers: defaultTrackers, infoTimeout: 30 * time.Second,
		live: map[string]*live{}, state: map[string]*diskState{}, stop: make(chan struct{}),
	}, nil
}

func (s *TorrentStreamer) Close() {
	select {
	case <-s.stop:
		return
	default:
		close(s.stop)
	}
	s.mu.Lock()
	for h, l := range s.live {
		s.saveState(h, l.t)
	}
	s.mu.Unlock()
	s.client.Close()
	s.store.Close()
}

// acquire loads (or reuses) a torrent and counts the caller as a reader.
func (s *TorrentStreamer) acquire(hash string) *live {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.live[hash]
	if l == nil {
		t, _ := s.client.AddTorrentInfoHash(metainfo.NewHashFromHex(hash))
		// A file list saved earlier spares waiting for peers to send it.
		if b, err := os.ReadFile(filepath.Join(s.dir, hash+".info")); err == nil && t.Info() == nil {
			if err := t.SetInfoBytes(b); err != nil {
				log.Printf("saved file list of %s: %v", hash, err)
			}
		}
		if len(s.trackers) > 0 {
			t.AddTrackers(s.trackers)
		}
		if s.onAdd != nil {
			s.onAdd(t)
		}
		l = &live{t: t}
		s.live[hash] = l
	}
	l.readers++
	l.used = time.Now()
	return l
}

// release never drops the torrent: a player that retries after a metadata
// timeout then resumes peer discovery, and the idle sweep cleans up later.
func (s *TorrentStreamer) release(hash string, l *live) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l.readers--
	l.used = time.Now()
	s.saveState(hash, l.t)
	os.Chtimes(filepath.Join(s.dir, hash), l.used, l.used)
}

func (s *TorrentStreamer) ServePlay(w http.ResponseWriter, r *http.Request, hash string, idx int) {
	l := s.acquire(hash)
	defer s.release(hash, l)

	timer := time.NewTimer(s.infoTimeout)
	defer timer.Stop()
	select {
	case <-l.t.GotInfo():
	case <-timer.C:
		http.Error(w, "no peers answered with torrent metadata", http.StatusGatewayTimeout)
		return
	case <-r.Context().Done():
		return
	case <-s.stop:
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}

	files := l.t.Files()
	if len(files) == 0 {
		http.Error(w, "torrent has no files", http.StatusNotFound)
		return
	}
	lengths := make([]int64, len(files))
	paths := make([]string, len(files))
	for i, f := range files {
		lengths[i], paths[i] = f.Length(), f.Path()
	}
	f := files[pickFileFor(paths, lengths, idx, r.URL.Query().Get("ep"))]
	name := filepath.Base(f.Path())
	ct := contentTypes[strings.ToLower(filepath.Ext(name))]
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-store")

	// Fetch the rest of the file too, behind what the player reads, so
	// seeking ahead is instant once it arrives and the file ends up local.
	f.Download()
	rd := f.NewReader()
	defer rd.Close()
	rd.SetResponsive()
	rd.SetReadahead(readahead)
	rd.SetContext(r.Context())
	http.ServeContent(w, r, name, time.Time{}, &lazySeeker{r: rd, size: f.Length()})
}

// Status lists loaded torrents, then those only on disk, most recently used
// first.
func (s *TorrentStreamer) Status() []TorrentInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	byHash := map[string]*TorrentInfo{}
	now := time.Now()
	for h, l := range s.live {
		e := &TorrentInfo{Hash: h, Name: "(waiting for metadata)", Active: true, Readers: l.readers, Used: l.used}
		st := l.t.Stats()
		e.Peers = st.ActivePeers
		got := st.BytesReadUsefulData.Int64()
		if dt := now.Sub(l.sampleAt).Seconds(); !l.sampleAt.IsZero() && dt > 0 {
			e.Speed = int64(float64(got-l.sampleBytes) / dt)
		}
		l.sampleAt, l.sampleBytes = now, got
		if st := s.currentState(h, l.t); st != nil {
			e.Name = l.t.Name()
			m := mainFile(st)
			e.Size, e.Done = m.Length, m.Done
			e.Preloading = l.preloadUntil.After(now) && m.Done < m.Length
		}
		byHash[h] = e
	}
	dirs, _ := os.ReadDir(s.dir)
	for _, d := range dirs {
		h := d.Name()
		if !d.IsDir() || !hashRe.MatchString(h) {
			continue
		}
		e := byHash[h]
		if e == nil {
			e = &TorrentInfo{Hash: h, Name: h}
			if fi, err := d.Info(); err == nil {
				e.Used = fi.ModTime()
			}
			if st := s.loadState(h); st != nil {
				m := mainFile(st)
				e.Name, e.Size, e.Done = filepath.Base(m.Path), m.Length, m.Done
			}
			byHash[h] = e
		}
		e.OnDisk = diskUsage(filepath.Join(s.dir, h))
	}
	out := make([]TorrentInfo, 0, len(byHash))
	for _, e := range byHash {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		return out[i].Used.After(out[j].Used)
	})
	return out
}

// mainFile is a torrent's largest file, the one a release is about.
func mainFile(st *diskState) fileState {
	var m fileState
	for _, f := range st.Files {
		if f.Length > m.Length {
			m = f
		}
	}
	return m
}

func mainDone(st *diskState) bool {
	if st == nil {
		return false
	}
	m := mainFile(st)
	return m.Length > 0 && m.Done >= m.Length
}

// Preload downloads a torrent's main file in the background and keeps the
// torrent loaded until it is complete (for a day at most).
func (s *TorrentStreamer) Preload(hash string) {
	l := s.acquire(hash)
	s.mu.Lock()
	l.preloadUntil = time.Now().Add(24 * time.Hour)
	s.mu.Unlock()
	go func() {
		defer s.release(hash, l)
		select {
		case <-l.t.GotInfo():
		case <-s.stop:
			return
		}
		var main *torrent.File
		for _, f := range l.t.Files() {
			if main == nil || f.Length() > main.Length() {
				main = f
			}
		}
		if main != nil {
			main.Download()
		}
	}()
}

// Delete unloads a torrent and removes its data.
func (s *TorrentStreamer) Delete(hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.live[hash]; l != nil {
		if l.readers > 0 {
			return errors.New("it is playing right now")
		}
		l.t.Drop()
		delete(s.live, hash)
	}
	if err := os.RemoveAll(filepath.Join(s.dir, hash)); err != nil {
		return err
	}
	os.Remove(filepath.Join(s.dir, hash+".json"))
	os.Remove(filepath.Join(s.dir, hash+".info"))
	s.done.forget(metainfo.NewHashFromHex(hash))
	delete(s.state, hash)
	log.Printf("deleted %s", hash)
	return nil
}

// lazySeeker defers seeks until data is actually read, so ServeContent's
// size probe (seek to end, seek back) doesn't make the client fetch the tail.
type lazySeeker struct {
	r      io.ReadSeeker
	size   int64
	want   int64
	actual int64
}

func (l *lazySeeker) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		off += l.want
	case io.SeekEnd:
		off += l.size
	}
	if off < 0 {
		return 0, fs.ErrInvalid
	}
	l.want = off
	return off, nil
}

func (l *lazySeeker) Read(p []byte) (int, error) {
	if l.want != l.actual {
		if _, err := l.r.Seek(l.want, io.SeekStart); err != nil {
			return 0, err
		}
		l.actual = l.want
	}
	n, err := l.r.Read(p)
	l.want += int64(n)
	l.actual = l.want
	return n, err
}

// pickFile returns idx when it names a file, else the largest file.
func pickFile(lengths []int64, idx int) int {
	if idx >= 0 && idx < len(lengths) {
		return idx
	}
	best := 0
	for i, n := range lengths {
		if n > lengths[best] {
			best = i
		}
	}
	return best
}

type entry struct {
	hash   string
	size   int64
	used   time.Time
	active bool
}

// evict returns the hashes to delete, least recently used first, so the
// total drops to limit. Torrents being read are never chosen.
func evict(entries []entry, limit int64) []string {
	var total int64
	for _, e := range entries {
		total += e.size
	}
	es := append([]entry(nil), entries...)
	sort.Slice(es, func(i, j int) bool { return es[i].used.Before(es[j].used) })
	var out []string
	for _, e := range es {
		if total <= limit {
			break
		}
		if e.active {
			continue
		}
		total -= e.size
		out = append(out, e.hash)
	}
	return out
}

func (s *TorrentStreamer) janitor() {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			s.sweep()
		case <-s.stop:
			return
		}
	}
}

// sweep drops torrents nobody has read for cfg.Idle, then deletes cached
// data, oldest first, until the cache fits in cfg.CacheBytes.
func (s *TorrentStreamer) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Data of a torrent dropped in this pass is left for the next one, so a
	// write still in flight can't recreate state we just deleted.
	justDropped := map[string]bool{}
	for h, l := range s.live {
		s.saveState(h, l.t)
		if l.preloadUntil.After(time.Now()) && !mainDone(s.loadState(h)) {
			continue // still preloading
		}
		if l.readers == 0 && time.Since(l.used) >= s.cfg.Idle {
			s.saveState(h, l.t)
			l.t.Drop()
			delete(s.live, h)
			justDropped[h] = true
		}
	}
	dirs, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	var entries []entry
	for _, d := range dirs {
		if !d.IsDir() || !hashRe.MatchString(d.Name()) {
			continue
		}
		e := entry{hash: d.Name()}
		if l := s.live[e.hash]; l != nil {
			e.active, e.used = true, l.used
		} else if justDropped[e.hash] {
			e.active, e.used = true, time.Now()
		} else if fi, err := d.Info(); err == nil {
			e.used = fi.ModTime()
		}
		e.size = diskUsage(filepath.Join(s.dir, e.hash))
		entries = append(entries, e)
	}
	for _, h := range evict(entries, s.cfg.CacheBytes) {
		if err := os.RemoveAll(filepath.Join(s.dir, h)); err != nil {
			log.Printf("evict %s: %v", h, err)
			continue
		}
		s.done.forget(metainfo.NewHashFromHex(h))
		os.Remove(filepath.Join(s.dir, h+".json"))
		os.Remove(filepath.Join(s.dir, h+".info"))
		delete(s.state, h)
		log.Printf("evicted %s", h)
	}
}

// saveState records per-file progress of a torrent whose metadata is known.
// Callers hold s.mu.
func (s *TorrentStreamer) saveState(hash string, t *torrent.Torrent) {
	st := s.currentState(hash, t)
	if st == nil {
		return
	}
	s.state[hash] = st
	if b, err := json.Marshal(st); err == nil {
		os.WriteFile(filepath.Join(s.dir, hash+".json"), b, 0o644)
	}
	info := filepath.Join(s.dir, hash+".info")
	if _, err := os.Stat(info); os.IsNotExist(err) {
		os.WriteFile(info, t.Metainfo().InfoBytes, 0o644)
	}
}

// currentState is a loaded torrent's progress, never below what was
// recorded: after a restart the client re-checks data already on disk and
// counts it as missing until then. Callers hold s.mu.
func (s *TorrentStreamer) currentState(hash string, t *torrent.Torrent) *diskState {
	if t.Info() == nil {
		return nil
	}
	st := &diskState{}
	for _, f := range t.Files() {
		st.Files = append(st.Files, fileState{Path: f.Path(), Length: f.Length(), Done: f.BytesCompleted()})
	}
	keepDone(s.storedState(hash), st)
	return st
}

// keepDone raises each file's progress in cur to what prev recorded for it.
func keepDone(prev, cur *diskState) {
	if prev == nil {
		return
	}
	for i, f := range cur.Files {
		for _, p := range prev.Files {
			if p.Path == f.Path && p.Length == f.Length && p.Done > f.Done {
				cur.Files[i].Done = p.Done
			}
		}
	}
}

// loadState returns the progress of a torrent. Callers hold s.mu.
func (s *TorrentStreamer) loadState(hash string) *diskState {
	if l := s.live[hash]; l != nil && l.t.Info() != nil {
		return s.currentState(hash, l.t)
	}
	return s.storedState(hash)
}

// storedState is the last recorded progress of a torrent. Callers hold s.mu.
func (s *TorrentStreamer) storedState(hash string) *diskState {
	if st, ok := s.state[hash]; ok {
		return st
	}
	b, err := os.ReadFile(filepath.Join(s.dir, hash+".json"))
	if err != nil {
		s.state[hash] = nil
		return nil
	}
	st := &diskState{}
	if json.Unmarshal(b, st) != nil || len(st.Files) == 0 {
		st = nil
	}
	s.state[hash] = st
	return st
}

// Cached reports whether the file idx/ep selects is (at least 95%) on disk.
func (s *TorrentStreamer) Cached(hash string, idx int, ep string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.loadState(hash)
	if st == nil {
		return false
	}
	paths := make([]string, len(st.Files))
	lengths := make([]int64, len(st.Files))
	for i, f := range st.Files {
		paths[i], lengths[i] = f.Path, f.Length
	}
	f := st.Files[pickFileFor(paths, lengths, idx, ep)]
	return f.Length > 0 && f.Done*100 >= f.Length*95
}
