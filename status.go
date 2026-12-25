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
	names := map[string]string{}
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
		names[e.Hash] = e.Name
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
		"Qualities": a.qualityRows(),
		"Watched":   a.watchRows(names),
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

// statusTmpl is self-contained: the page shows add-on links with the token in
// them, so it loads nothing from other sites. It is laid out for phones first;
// wider screens (and TVs) get one row per torrent.
var statusTmpl = template.Must(template.New("status").Funcs(template.FuncMap{"bytes": humanBytes}).Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<meta name="color-scheme" content="dark"><meta name="theme-color" content="#0d0d0d">
<noscript><meta http-equiv="refresh" content="5"></noscript>
<title>Umbrel Streams · Torrents</title>
<style>
*{box-sizing:border-box}
html{-webkit-text-size-adjust:100%}
body{margin:0 auto;max-width:1400px;background:#0d0d0d;color:#eee;font:16px/1.4 system-ui,sans-serif;
 padding:16px;padding:calc(16px + env(safe-area-inset-top)) calc(16px + env(safe-area-inset-right)) calc(24px + env(safe-area-inset-bottom)) calc(16px + env(safe-area-inset-left))}
header{display:flex;align-items:center;justify-content:space-between}
h1{font-size:26px;line-height:1.2;margin:0}
h2{font-size:20px;line-height:1.2;margin:28px 0 8px}
a{color:#6aaeff}
header a{padding:12px 0 12px 16px}
p{color:#aaa;margin:4px 0 16px}
form{margin:0}
.t{padding:14px;margin:0 0 10px;background:#1c1c1c;border-radius:12px}
.name{font-size:17px;line-height:1.3;overflow-wrap:anywhere;display:-webkit-box;-webkit-box-orient:vertical;-webkit-line-clamp:2;overflow:hidden}
.meta{color:#aaa;font-size:14px;margin-top:4px;overflow-wrap:anywhere}
.st{color:#ddd;font-size:14px;font-weight:600;margin-bottom:4px}
.Playing{color:#7ee787}.Downloading,.Preloading{color:#6aaeff}
.bar{height:6px;background:#333;border-radius:3px;margin-top:10px;overflow:hidden}
.bar i{display:block;height:6px;background:#4f9dff}
.w{padding:12px 0;border-top:1px solid #2a2a2a}
.act{display:flex;gap:8px;margin-top:12px}
.act form{flex:1}
button,.btn{display:block;width:100%;min-height:48px;padding:8px 14px;font:inherit;line-height:1.2;text-align:center;text-decoration:none;
 border-radius:10px;border:3px solid transparent;background:#2a2a2a;color:#ddd;cursor:pointer;touch-action:manipulation}
.btn{display:flex;align-items:center;justify-content:center}
button:focus,.btn:focus{outline:none;border-color:#fff}
.del{background:#3a1d22;color:#ff8a9a}
.pre{background:#1d2a3a;color:#8fc1ff}
.btn,.modes .on{background:#2563eb;color:#fff}
.modes{display:grid;grid-template-columns:1fr 1fr;gap:8px;margin-top:12px}
.most{grid-template-columns:1fr 1fr 1fr}
.man{display:grid;grid-template-columns:1fr 1fr;gap:8px;margin:0 0 16px}
.man input{grid-column:1/-1;width:100%;min-width:0;min-height:48px;background:#111;color:#ddd;border:1px solid #444;border-radius:10px;padding:8px 12px;font:inherit;text-overflow:ellipsis}
#off{position:sticky;top:0;z-index:1;margin:8px 0;padding:12px 14px;background:#3a1d22;color:#ff8a9a;border-radius:10px}
@media(min-width:760px){
 body{font-size:20px;padding:32px}
 h1{font-size:32px}h2{font-size:26px;margin-top:36px}
 .t{display:flex;align-items:center;gap:20px;padding:16px 20px;margin-bottom:12px}
 .main{flex:1;min-width:0}
 .name{font-size:22px}
 .meta,.st{font-size:17px}
 .st{width:120px;margin:0}
 .act{margin:0}
 button,.btn{width:auto;font-size:18px;padding:8px 18px;white-space:nowrap}
 .modes{display:flex;flex-wrap:wrap;justify-content:flex-end;margin:0}
 .man{display:flex}
 .man input{flex:1}
}
@media(min-width:760px) and (max-width:1099px){
 .dev{display:block}
 .dev .modes{justify-content:flex-start;margin-top:12px}
}
</style></head><body>
<header><h1>Torrents</h1><a href="/">Back to the app</a></header>
<p id="off" role="status" hidden>Can't reach the server. Trying again.</p>
<div id="live">
<p>Torrent cache {{.Disk}} of {{.DiskMax}}<br>Converted video {{.HLS}} of {{.HLSMax}}</p>
{{range .Rows}}
<div class="t">
 <div class="st {{if eq .State "▶ Playing"}}Playing{{else}}{{.State}}{{end}}">{{.State}}</div>
 <div class="main">
  <div class="name">{{.Name}}</div>
  <div class="meta">{{if .Progress}}{{.Progress}} · {{end}}{{.Detail}}{{if .OnDisk}} · {{printf "%s on disk" (bytes .OnDisk)}}{{end}}{{if .Transcoded}} · {{.Transcoded}} converted{{end}}</div>
  {{if .Progress}}<div class="bar"><i style="width:{{.Progress}}"></i></div>{{end}}
 </div>
 <div class="act">
  {{if .CanPreload}}<form method="post" action="/status/preload">
   <input type="hidden" name="hash" value="{{.Hash}}">
   <button class="pre" type="submit" data-k="p{{.Hash}}">Preload</button>
  </form>{{end}}
  <form method="post" action="/status/delete" onsubmit="return confirm('Delete this torrent from the cache?')">
   <input type="hidden" name="hash" value="{{.Hash}}">
   <button class="del" type="submit" data-k="d{{.Hash}}">Delete</button>
  </form>
 </div>
</div>
{{else}}
<p>Nothing loaded or cached.</p>
{{end}}
{{if .Watched}}<h2>Watched</h2>
{{range .Watched}}<div class="w">
 <div class="name">{{.Title}}</div>
 <div class="meta">{{.Device}} · {{if .Now}}<span class="Playing">watching now</span>, since {{end}}<time datetime="{{.When}}">{{.Ago}}</time> · {{.For}} · {{.What}}</div>
</div>
{{end}}{{end}}
{{if .Devices}}<h2>Devices</h2>
<p>Auto sends the original and converts to H.264 only what a device can't play. Away from home, everything is converted to 1080p, 720p or 480p, as the connection allows, unless you choose Original.</p>
{{range $d := .Devices}}<div class="t dev">
 <div class="main"><div class="name">{{.Name}}</div><div class="meta">{{.Detail}}</div></div>
 <form class="modes" method="post" action="/status/device">
  <input type="hidden" name="id" value="{{.ID}}">
  {{range .Modes}}<button name="mode" value="{{.Mode}}" data-k="{{.Mode}} {{$d.ID}}" aria-pressed="{{.On}}"{{if .On}} class="on"{{end}}>{{.Label}}</button>{{end}}
 </form>
</div>
{{end}}{{end}}
{{if .Qualities}}<h2>Quality away from home</h2>
<p>The most each app gets, from its next play on. 1080p takes about 6 Mbit/s, 720p 3 and 480p 1.5. Auto follows the connection in apps that can switch. Apple TV and mpv players can't, and get 1080p.</p>
{{range $q := .Qualities}}<div class="t dev">
 <div class="main"><div class="name">{{.App}}</div></div>
 <form class="modes most" method="post" action="/status/quality">
  <input type="hidden" name="app" value="{{.App}}">
  {{range .Modes}}<button name="q" value="{{.Mode}}" data-k="q{{.Mode}} {{$q.App}}" aria-pressed="{{.On}}"{{if .On}} class="on"{{end}}>{{.Label}}</button>{{end}}
 </form>
</div>
{{end}}{{end}}
</div>
<h2>Add to a device</h2>
{{range .Manifests}}<div class="man">
 <input readonly aria-label="Add-on link" value="{{.URL}}" onfocus="this.select()">
 <button type="button" onclick="copyURL(this)">Copy link</button>
 {{if .Install}}<a class="btn" href="{{.Install}}">Add to Nuvio</a>{{end}}
</div>{{end}}
<script>
function copyURL(b){var i=b.previousElementSibling;i.select();
 var ok=function(){b.textContent='Copied'};
 if(navigator.clipboard&&window.isSecureContext){navigator.clipboard.writeText(i.value).then(ok)}
 else if(document.execCommand('copy')){ok()}}
// The server does not know the reader's time zone.
function times(){document.querySelectorAll('time').forEach(function(t){
 t.textContent=new Date(t.dateTime).toLocaleString([],{day:'numeric',month:'short',hour:'2-digit',minute:'2-digit'})})}
times();
// Update the list in place: reloading would lose the scroll position and
// swallow taps. A button being pressed is left alone, and focus is kept.
(function(){
 var live=document.getElementById('live'),off=document.getElementById('off'),last='';
 function tick(){
  if(document.hidden){return next()}
  fetch('/status',{cache:'no-store'}).then(function(r){if(!r.ok){throw r.status}return r.text()}).then(function(t){
   var n=new DOMParser().parseFromString(t,'text/html').getElementById('live');
   if(!n){throw 'no list'}
   off.hidden=true;
   if(n.innerHTML===last||live.querySelector('button:active')){return}
   last=n.innerHTML;
   var k=live.contains(document.activeElement)&&document.activeElement.getAttribute('data-k');
   live.innerHTML=last;
   times();
   if(k){live.querySelectorAll('[data-k]').forEach(function(b){if(b.getAttribute('data-k')===k){b.focus({preventScroll:true})}})}
  }).catch(function(){off.hidden=false}).then(next)}
 function next(){setTimeout(tick,5000)}
 next();
})();
</script>
</body></html>
`))
