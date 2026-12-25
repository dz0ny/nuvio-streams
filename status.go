package main

import (
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// statusPage shows what the torrent client is doing and what is cached,
// with a button to delete each torrent's data.
func (a *addon) statusPage(w http.ResponseWriter, r *http.Request) {
	list := a.streamer.Status()
	hls := a.hlsUsage()
	type row struct {
		TorrentInfo
		State, Progress, Detail, Transcoded string
		CanPreload                          bool
	}
	var rows []row
	var disk, hlsTotal int64
	for _, e := range list {
		rw := row{TorrentInfo: e, CanPreload: e.Size > 0 && e.Done < e.Size && !e.Preloading}
		switch {
		case e.Readers > 0:
			rw.State = "▶ Playing"
		case e.Preloading:
			rw.State = "Preloading"
		case e.Active && e.Done < e.Size:
			rw.State = "Downloading"
		case e.Active:
			rw.State = "Loaded"
		default:
			rw.State = "Cached"
		}
		if e.Size > 0 {
			rw.Progress = fmt.Sprintf("%d%%", e.Done*100/e.Size)
		}
		var d []string
		if e.Size > 0 {
			d = append(d, humanBytes(e.Done)+" of "+humanBytes(e.Size))
		}
		if e.Active {
			d = append(d, fmt.Sprintf("%d peers", e.Peers), humanBytes(e.Speed)+"/s")
		} else if !e.Used.IsZero() {
			d = append(d, "used "+ago(e.Used))
		}
		rw.Detail = strings.Join(d, " · ")
		if n := hls[e.Hash]; n > 0 {
			rw.Transcoded = humanBytes(n)
		}
		disk += e.OnDisk
		rows = append(rows, rw)
	}
	for _, n := range hls {
		hlsTotal += n
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	err := statusTmpl.Execute(w, map[string]any{
		"Manifests": a.manifests(r),
		"Rows":      rows,
		"Devices":   a.deviceRows(),
		"Disk":      humanBytes(disk),
		"DiskMax":   humanBytes(a.cfg.CacheBytes),
		"HLS":       humanBytes(hlsTotal),
		"HLSMax":    humanBytes(a.cfg.HLSCacheBytes),
	})
	if err != nil {
		log.Printf("status page: %v", err)
	}
}

type manifestLink struct {
	URL     string
	Install template.URL // stremio:// link Nuvio installs from; https only
}

// manifests lists the add-on's manifest at each configured origin.
func (a *addon) manifests(r *http.Request) []manifestLink {
	origins := strings.Split(a.cfg.AddonURLs, ",")
	if strings.TrimSpace(a.cfg.AddonURLs) == "" {
		origins = []string{baseURL(a.cfg, r)}
	}
	var out []manifestLink
	for _, o := range origins {
		o = strings.TrimRight(strings.TrimSpace(o), "/")
		if o == "" {
			continue
		}
		m := manifestLink{URL: o + "/" + a.cfg.Token + "/manifest.json"}
		// Nuvio turns stremio://host/path into https://host/path.
		if rest, ok := strings.CutPrefix(m.URL, "https://"); ok {
			m.Install = template.URL("stremio://" + rest)
		}
		out = append(out, m)
	}
	return out
}

// sameOrigin refuses forms posted from elsewhere: a cached password must not
// let another site's form act here.
func sameOrigin(w http.ResponseWriter, r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		if u, err := url.Parse(o); err != nil || u.Host != r.Host {
			http.Error(w, "forbidden", http.StatusForbidden)
			return false
		}
	}
	return true
}

// statusForm reads the torrent a status page button posts.
func statusForm(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !sameOrigin(w, r) {
		return "", false
	}
	hash := strings.ToLower(r.PostFormValue("hash"))
	if !hashRe.MatchString(hash) {
		http.Error(w, "bad torrent", http.StatusBadRequest)
		return "", false
	}
	return hash, true
}

// statusPreload starts downloading a torrent's main file.
func (a *addon) statusPreload(w http.ResponseWriter, r *http.Request) {
	hash, ok := statusForm(w, r)
	if !ok {
		return
	}
	a.streamer.Preload(hash)
	http.Redirect(w, r, "/status", http.StatusSeeOther)
}

// statusDelete removes a torrent's data and its transcoded segments.
func (a *addon) statusDelete(w http.ResponseWriter, r *http.Request) {
	hash, ok := statusForm(w, r)
	if !ok {
		return
	}
	if err := a.streamer.Delete(hash); err != nil {
		http.Error(w, "could not delete: "+err.Error(), http.StatusConflict)
		return
	}
	a.dropHLS(hash)
	http.Redirect(w, r, "/status", http.StatusSeeOther)
}

// dropHLS stops a torrent's encoders and deletes its transcoded segments.
func (a *addon) dropHLS(hash string) {
	a.hlsMu.Lock()
	for k, run := range a.runs {
		if strings.HasPrefix(k, hash+"/") {
			run.cancel()
			delete(a.runs, k)
		}
	}
	a.hlsMu.Unlock()
	dirs, _ := filepath.Glob(filepath.Join(a.cfg.DataDir, "hls", segmentVersion, hash+"-*"))
	for _, d := range dirs {
		os.RemoveAll(d)
	}
}

// hlsUsage is the disk used by transcoded segments, per torrent.
func (a *addon) hlsUsage() map[string]int64 {
	out := map[string]int64{}
	root := filepath.Join(a.cfg.DataDir, "hls", segmentVersion)
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		hash, _, _ := strings.Cut(rel, "-")
		if fi, err := d.Info(); err == nil {
			out[hash] += fi.Size()
		}
		return nil
	})
	return out
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}

var statusTmpl = template.Must(template.New("status").Funcs(template.FuncMap{"bytes": humanBytes}).Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="5">
<title>Umbrel Streams · Torrents</title>
<style>
body{margin:0;padding:32px;background:#0d0d0d;color:#eee;font:20px sans-serif}
h1{font-size:32px;margin:0 0 8px}
.sum{color:#aaa;margin:0 0 24px}
.t{display:flex;align-items:center;gap:20px;padding:16px 20px;margin:0 0 12px;background:#1c1c1c;border-radius:12px}
.main{flex:1;min-width:0}
.name{font-size:22px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.meta{color:#aaa;font-size:17px;margin-top:6px}
.bar{height:6px;background:#333;border-radius:3px;margin-top:10px}
.bar i{display:block;height:6px;background:#4f9dff;border-radius:3px}
.st{width:130px;font-size:18px}
.Playing{color:#7ee787}.Downloading,.Preloading{color:#4f9dff}
form{margin:0}
.man{display:flex;gap:8px;margin:6px 0;align-items:center}
.man input{flex:1;min-width:0;background:#111;color:#ddd;border:1px solid #333;border-radius:6px;padding:8px;font:inherit}
.btn{background:#2563eb;color:#fff;padding:8px 14px;border-radius:6px;text-decoration:none;white-space:nowrap}
.modes{display:flex;flex-wrap:wrap;gap:8px}
.modes button{background:#2a2a2a;color:#ccc}.modes button.on{background:#2563eb;color:#fff}
.dev .name,.dev .meta{white-space:normal}
h2{font-size:26px;margin:32px 0 8px}
.pre{background:#1d2a3a;color:#8fc1ff}
button{font-size:18px;padding:12px 18px;border-radius:10px;border:3px solid transparent;background:#3a1d22;color:#ff8a9a}
button:focus{outline:none;border-color:#fff}
a{color:#4f9dff}
</style></head><body>
<h1>Torrents</h1>
<script>
function copyURL(b){var i=b.previousElementSibling;i.select();
 var ok=function(){b.textContent='Copied'};
 if(navigator.clipboard&&window.isSecureContext){navigator.clipboard.writeText(i.value).then(ok)}
 else if(document.execCommand('copy')){ok()}}
</script>
<div class="add">
{{range .Manifests}}<div class="man">
 <input readonly value="{{.URL}}" onfocus="this.select()">
 <button type="button" onclick="copyURL(this)">Copy</button>
 {{if .Install}}<a class="btn" href="{{.Install}}">Add to Nuvio</a>{{end}}
</div>{{end}}
</div>
<p class="sum">Torrent cache {{.Disk}} of {{.DiskMax}} · Transcoded {{.HLS}} of {{.HLSMax}} · <a href="/">Back to the app</a></p>
{{range .Rows}}
<div class="t">
 <div class="st {{if eq .State "▶ Playing"}}Playing{{else}}{{.State}}{{end}}">{{.State}}</div>
 <div class="main">
  <div class="name">{{.Name}}</div>
  <div class="meta">{{if .Progress}}{{.Progress}} · {{end}}{{.Detail}}{{if .OnDisk}} · {{printf "%s on disk" (bytes .OnDisk)}}{{end}}{{if .Transcoded}} · {{.Transcoded}} transcoded{{end}}</div>
  {{if .Progress}}<div class="bar"><i style="width:{{.Progress}}"></i></div>{{end}}
 </div>
 {{if .CanPreload}}<form method="post" action="/status/preload">
  <input type="hidden" name="hash" value="{{.Hash}}">
  <button class="pre" type="submit">Preload</button>
 </form>{{end}}
 <form method="post" action="/status/delete" onsubmit="return confirm('Delete this torrent from the cache?')">
  <input type="hidden" name="hash" value="{{.Hash}}">
  <button type="submit">Delete</button>
 </form>
</div>
{{else}}
<p class="sum">Nothing loaded or cached.</p>
{{end}}
{{if .Devices}}<h2>Devices</h2>
<p class="sum">Auto sends the original and converts to H.264 only what a device can't play. Away from home, everything is converted to HD at up to 6 Mbit/s unless you choose Original.</p>
{{range .Devices}}<div class="t dev">
 <div class="main"><div class="name">{{.Name}}</div><div class="meta">{{.Detail}}</div></div>
 <form class="modes" method="post" action="/status/device">
  <input type="hidden" name="id" value="{{.ID}}">
  {{range .Modes}}<button name="mode" value="{{.Mode}}"{{if .On}} class="on"{{end}}>{{.Label}}</button>{{end}}
 </form>
</div>
{{end}}{{end}}
</body></html>
`))
