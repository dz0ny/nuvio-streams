package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// quality is one size conversions come in. Rates are in kbit/s: video on
// average and at most, then the whole stream's average and highest 6 s segment
// as announced to players.
type quality struct {
	Width, Height       int
	Rate, Max, Avg, Top int
}

// qualities, best first. The first is what everything gets that does not
// choose; players away from home move between them as the connection allows.
// 1080p stays near 6 Mbit/s so a home upload link carries it.
var qualities = []quality{
	{1920, 1080, 5000, 5600, 5500, 6600},
	{1280, 720, 2500, 2800, 2800, 3500},
	{854, 480, 1000, 1200, 1250, 1700},
}

// fit shrinks a picture to fit the quality. Limiting only the height would
// leave wide films too wide for many H.264 players.
func (q quality) fit() string {
	return fmt.Sprintf("w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2", q.Width, q.Height)
}

// size is what a w x h picture becomes, or the largest there is when unknown.
func (q quality) size(w, h int) (int, int) {
	if w <= 0 || h <= 0 {
		return q.Width &^ 1, q.Height
	}
	f := min(1, float64(q.Width)/float64(w), float64(q.Height)/float64(h))
	return int(float64(w)*f) &^ 1, int(float64(h)*f) &^ 1
}

// qualitiesFor leaves out those larger than a w x h source needs.
func qualitiesFor(w, h int) []quality {
	qs := qualities
	for w > 0 && h > 0 && len(qs) > 1 && w <= qs[1].Width && h <= qs[1].Height {
		qs = qs[1:]
	}
	return qs
}

// askedQuality is the one a request's q parameter names. named is false for a
// request without one, which gets the best.
func askedQuality(r *http.Request) (q quality, named bool) {
	for _, q := range qualities {
		if r.URL.Query().Get("q") == strconv.Itoa(q.Height) {
			return q, true
		}
	}
	return qualities[0], false
}

// adapts reports whether to offer the asking player all qualities: only when
// it is away, as the home network carries the best. Players built on FFmpeg
// can't switch, and would open every quality at the start.
func (a *addon) adapts(r *http.Request) bool {
	id, _ := a.devices.identify(r, a.local.atHome)
	ua := strings.ToLower(r.UserAgent()) // NuvioTV/MPVKit on Apple TV
	return isAway(id) && !strings.Contains(ua, "lavf") && !strings.Contains(ua, "mpv")
}

// masterPlaylist lists the qualities of a w x h video up to height most. Players that don't
// adapt take the first.
func masterPlaylist(w, h, most int, ep string) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	for _, q := range qualitiesFor(w, h) {
		if q.Height > most {
			continue
		}
		qw, qh := q.size(w, h)
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,RESOLUTION=%dx%d\nindex.m3u8?q=%d", q.Top*1000, q.Avg*1000, qw, qh, q.Height)
		if ep != "" {
			b.WriteString("&ep=" + ep)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// What an app gets at most away from home is chosen on the status page. It
// goes by app, as the address of a device out there keeps changing.

func (d *devices) mostPath() string { return filepath.Join(filepath.Dir(d.path), "quality.json") }

func appOf(id string) string { return id[strings.LastIndexByte(id, '/')+1:] }

// mostFor is the best quality for an app away from home.
func (d *devices) mostFor(app string) quality {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, q := range qualities {
		if q.Height == d.most[app] {
			return q
		}
	}
	return qualities[0]
}

// setMost stores the choice for an app, 0 for no limit. It reports whether
// there are such an app and such a quality.
func (d *devices) setMost(app string, height int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	known := false
	for id := range d.list {
		known = known || appOf(id) == app
	}
	ok := height == 0
	for _, q := range qualities[1:] {
		ok = ok || q.Height == height
	}
	if !known || !ok {
		return false
	}
	if d.most[app] = height; height == 0 {
		delete(d.most, app)
	}
	if d.path == "" {
		return true
	}
	b, err := json.Marshal(d.most)
	if err == nil {
		if err = os.WriteFile(d.mostPath()+".tmp", b, 0o600); err == nil {
			err = os.Rename(d.mostPath()+".tmp", d.mostPath())
		}
	}
	if err != nil {
		log.Printf("quality choices: %v", err)
	}
	return true
}

type qualityRow struct {
	App   string
	Modes []deviceMode
}

// qualityRows lists the choice for every app seen.
func (a *addon) qualityRows() []qualityRow {
	seen := map[string]bool{}
	var out []qualityRow
	for _, x := range a.devices.all() {
		app := appOf(x.ID)
		if seen[app] {
			continue
		}
		seen[app] = true
		a.devices.mu.Lock()
		most := a.devices.most[app]
		a.devices.mu.Unlock()
		row := qualityRow{App: app, Modes: []deviceMode{{"0", "Auto", most == 0}}}
		for _, q := range qualities[1:] { // Auto is the first
			row.Modes = append(row.Modes, deviceMode{strconv.Itoa(q.Height), strconv.Itoa(q.Height) + "p", most == q.Height})
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].App < out[j].App })
	return out
}

// statusQuality stores the choice made for an app on the status page.
func (a *addon) statusQuality(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(w, r) {
		return
	}
	h, err := strconv.Atoi(r.PostFormValue("q"))
	if err != nil || !a.devices.setMost(r.PostFormValue("app"), h) {
		http.Error(w, "unknown app or quality", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/status", http.StatusSeeOther)
}
