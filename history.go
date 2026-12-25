package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The status page lists what was watched, on which device and for how long.
const (
	watchKeep   = 200              // entries remembered
	watchShow   = 30               // entries listed
	watchMin    = time.Minute      // less than that is trying a release out
	watchResume = 6 * time.Hour    // a longer break starts a new entry
	watchNow    = 90 * time.Second // since the last read: still watching
)

// watch is one sitting of one video on one device.
type watch struct {
	Device string        `json:"device"`
	Name   string        `json:"name"` // of the device
	Hash   string        `json:"hash"`
	File   string        `json:"file"` // which one of the torrent
	Title  string        `json:"title,omitempty"`
	What   string        `json:"what"` // it was sent
	Start  time.Time     `json:"start"`
	Last   time.Time     `json:"last"`
	Active time.Duration `json:"active"`
}

type history struct {
	path string // "" keeps it in memory

	mu    sync.Mutex
	list  []*watch // oldest first
	saved time.Time
}

func newHistory(dataDir string) *history {
	h := &history{}
	if dataDir == "" {
		return h
	}
	h.path = filepath.Join(dataDir, "history.json")
	if b, err := os.ReadFile(h.path); err == nil {
		var l []*watch
		if err := json.Unmarshal(b, &l); err != nil {
			log.Printf("history: %v", err)
		}
		for _, e := range l {
			if e != nil {
				h.list = append(h.list, e)
			}
		}
	}
	return h
}

// save writes the entries worth listing. Callers hold h.mu.
func (h *history) save(now time.Time) {
	h.saved = now
	if h.path == "" {
		return
	}
	l := []*watch{}
	for _, e := range h.list {
		if e.Active >= watchMin {
			l = append(l, e)
		}
	}
	b, err := json.Marshal(l)
	if err == nil {
		if err = os.WriteFile(h.path+".tmp", b, 0o600); err == nil {
			err = os.Rename(h.path+".tmp", h.path)
		}
	}
	if err != nil {
		log.Printf("history: %v", err)
	}
}

// took notes that a device read some of a video now. It returns the entry
// when that began a new one.
func (h *history) took(now time.Time, e watch) *watch {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.list) - 1; i >= 0; i-- {
		o := h.list[i]
		if o.Device != e.Device || o.Hash != e.Hash || o.File != e.File || now.Sub(o.Last) > watchResume {
			continue
		}
		had := o.Active
		o.Active += max(0, min(now.Sub(o.Last), time.Minute))
		o.Last, o.What = now, e.What
		if o.Active >= watchMin && (had < watchMin || now.Sub(h.saved) >= time.Minute) {
			h.save(now)
		}
		return nil
	}
	e.Start, e.Last = now, now
	h.list = append(h.list, &e)
	if n := len(h.list) - watchKeep; n > 0 {
		h.list = append([]*watch(nil), h.list[n:]...)
	}
	return &e
}

func (h *history) setTitle(e *watch, title string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e.Title = title
}

// recent returns copies of the entries to list, the last watched first.
func (h *history) recent() []watch {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []watch{}
	for _, e := range h.list {
		if e.Active >= watchMin {
			out = append(out, *e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Last.After(out[j].Last) })
	return out[:min(len(out), watchShow)]
}

// watched notes a read of a video. name is its file name, if known.
func (a *addon) watched(r *http.Request, hash string, idx int, ep, name, what string) {
	if r.Method != http.MethodGet {
		return
	}
	id, device := a.devices.identify(r, a.local.atHome)
	e := a.history.took(a.devices.now(), watch{Device: id, Name: device, Hash: hash, File: strconv.Itoa(idx) + "/" + ep, Title: name, What: what})
	if e == nil {
		return
	}
	if typ, vid, ok := strings.Cut(a.devices.titleOf(hash), "/"); ok && a.titles.cinemeta != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if t, err := a.titleName(ctx, typ, vid, ep); err != nil {
				log.Printf("title of %s: %v", vid, err)
			} else {
				a.history.setTitle(e, t)
			}
		}()
	}
}

// titleName is what people call a title: "The Boys S01E01", "Heat (1995)".
func (a *addon) titleName(ctx context.Context, typ, id, ep string) (string, error) {
	imdb, _, _ := parseID(id)
	m, err := a.titles.lookup(ctx, typ, imdb)
	if err != nil {
		return "", err
	}
	if ep == "" {
		ep = episodeTag(typ, id)
	}
	if ep != "" {
		return m.name + " " + ep, nil
	}
	if m.year != "" {
		return m.name + " (" + m.year + ")", nil
	}
	return m.name, nil
}

// watchOriginal counts what a player reads of the file itself.
func (a *addon) watchOriginal(w http.ResponseWriter, r *http.Request, hash string, idx int) http.ResponseWriter {
	ep := r.URL.Query().Get("ep")
	if !tagRe.MatchString(ep) {
		ep = ""
	}
	name := r.PathValue("name")
	if name == "video" {
		name = ""
	}
	src := a.hlsSource(hash, idx, ep)
	var last time.Time
	return &playWriter{w, func(int) {
		now := a.devices.now()
		if now.Sub(last) < time.Second {
			return // players take thousands of pieces
		}
		last = now
		what := "original"
		if f, ok := a.knownFormat(src); ok && f.Codec != "" {
			what += ", " + f.String()
		}
		a.watched(r, hash, idx, ep, name, what)
	}}
}

type watchRow struct {
	Title, Device, For, What string
	When                     string // RFC 3339, shown in the reader's time zone
	Ago                      string
	Now                      bool
}

// watchRows lists the history. names has torrent names by hash, for videos
// whose title is not known.
func (a *addon) watchRows(names map[string]string) []watchRow {
	var out []watchRow
	now := a.devices.now()
	for _, e := range a.history.recent() {
		row := watchRow{Title: e.Title, Device: e.Name, What: e.What, For: spell(e.Active),
			When: e.Start.UTC().Format(time.RFC3339), Ago: ago(e.Start), Now: now.Sub(e.Last) < watchNow}
		if row.Title == "" {
			row.Title = names[e.Hash]
		}
		if row.Title == "" {
			row.Title = "Unknown title"
		}
		out = append(out, row)
	}
	return out
}

func spell(d time.Duration) string {
	if m := int(d.Minutes()); m < 60 {
		return fmt.Sprintf("%d min", m)
	} else {
		return fmt.Sprintf("%d h %d min", m/60, m%60)
	}
}
