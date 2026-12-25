package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Stream is one Stremio stream object; kept loose so unknown upstream fields
// pass through untouched.
type Stream = map[string]any

const streamTTL = 30 * time.Minute

type cached struct {
	at      time.Time
	streams []Stream
}

type torrentio struct {
	base, opts string
	client     *http.Client
	mu         sync.Mutex
	cache      map[string]cached
}

func newTorrentio(cfg Config) *torrentio {
	return &torrentio{
		base:   strings.TrimRight(cfg.TorrentioURL, "/"),
		opts:   strings.Trim(cfg.TorrentioOpts, "/"),
		client: &http.Client{Timeout: 15 * time.Second},
		cache:  map[string]cached{},
	}
}

func (t *torrentio) fetch(ctx context.Context, typ, id string) ([]Stream, error) {
	key := typ + "/" + id
	t.mu.Lock()
	c, ok := t.cache[key]
	t.mu.Unlock()
	if ok && time.Since(c.at) < streamTTL {
		return c.streams, nil
	}
	u := t.base
	if t.opts != "" {
		u += "/" + t.opts
	}
	u += "/stream/" + typ + "/" + id + ".json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36")
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	var body struct {
		Streams []Stream `json:"streams"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
		return nil, err
	}
	t.mu.Lock()
	if len(t.cache) > 500 {
		for k, v := range t.cache {
			if time.Since(v.at) >= streamTTL {
				delete(t.cache, k)
			}
		}
	}
	t.cache[key] = cached{time.Now(), body.Streams}
	t.mu.Unlock()
	return body.Streams, nil
}

// streams turns Torrentio's results into HTTP links back to this server,
// marks files already on disk as local, and keeps the best per resolution.
// Jackett is slow, so it is asked only when Torrentio has nothing usable.
// Upstream trouble only removes that source's results.
func (a *addon) streams(r *http.Request, typ, id string) []Stream {
	tor, err := a.upstream.fetch(r.Context(), typ, id)
	if err != nil {
		log.Printf("torrentio %s/%s: %v", typ, id, err)
	}
	out := a.links(r, typ, id, tor)
	jk := 0
	if len(out) == 0 && a.jackett != nil {
		res, err := a.jackett.fetch(r.Context(), typ, id)
		if err != nil {
			log.Printf("jackett %s/%s: %v", typ, id, err)
		}
		jk = len(res)
		out = a.links(r, typ, id, res)
	}
	log.Printf("streams %s/%s: torrentio %d, jackett %d", typ, id, len(tor), jk)
	return bracket(out, 2)
}

// links rewrites upstream streams into this server's links, dropping
// duplicates and unwanted releases.
func (a *addon) links(r *http.Request, typ, id string, in []Stream) []Stream {
	ep := episodeTag(typ, id)
	base := baseURL(a.cfg, r) + "/" + url.PathEscape(a.cfg.Token) + "/play/"
	// The hosted NuvioTV web app (it sends the web password) gets links that
	// transcode to H.264/AAC, since browsers can't play most torrent files.
	web := a.isWebClient(r)
	if web {
		base = baseURL(a.cfg, r) + "/web/hls/"
	}
	// Devices away from home get every video converted (see device.always).
	// Linking straight to that spares them a redirect from one kind of stream
	// to another.
	hls := web
	if id, _ := a.devices.identify(r, a.local.atHome); !web && a.transcoder != nil && isAway(id) && !a.devices.wantsOriginal(id) {
		hls = true
		base = baseURL(a.cfg, r) + "/" + url.PathEscape(a.cfg.Token) + "/hls/"
	}
	out := []Stream{}
	seen := map[string]bool{}
	for _, s := range in {
		hash, _ := s["infoHash"].(string)
		hash = strings.ToLower(hash)
		if !hashRe.MatchString(hash) || seen[hash] || isUnwanted(s) {
			continue
		}
		seen[hash] = true
		a.devices.listed(hash, typ+"/"+id)
		idx := -1
		if f, ok := s["fileIdx"].(float64); ok && f >= 0 {
			idx = int(f)
		}
		hints := map[string]any{}
		if h, ok := s["behaviorHints"].(map[string]any); ok {
			for k, v := range h {
				hints[k] = v
			}
		}
		hints["notWebReady"] = !hls
		name := "video"
		if fn, _ := hints["filename"].(string); fn != "" && fn != "." && fn != ".." {
			name = fn
		}
		n := Stream{}
		for k, v := range s {
			switch k {
			case "infoHash", "fileIdx", "sources", "behaviorHints":
			default:
				n[k] = v
			}
		}
		n["behaviorHints"] = hints
		u := base + hash + "/" + strconv.Itoa(idx) + "/" + url.PathEscape(name)
		if hls {
			u = base + hash + "/" + strconv.Itoa(idx) + "/index.m3u8"
		}
		if ep != "" && (idx < 0 || hls) {
			u += "?ep=" + ep
		}
		n["url"] = u
		if a.streamer.Cached(hash, idx, ep) {
			label, _ := n["name"].(string)
			n["name"] = "⚡ Local · " + label
			n["_local"] = true
		}
		out = append(out, n)
	}
	return out
}

// isRussian reports a release written in Cyrillic, or flagged Russian (🇷🇺)
// without being a multi-audio release (where Russian is one of many tracks).
func isRussian(s Stream) bool {
	title, _ := s["title"].(string)
	for _, r := range title {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return strings.Contains(title, "🇷🇺") && !hasWord(title, "MULTI", "DUAL")
}

// hasWord reports whether title contains any of the words, case-insensitively.
func hasWord(title string, ws ...string) bool {
	for _, w := range strings.FieldsFunc(title, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		for _, x := range ws {
			if strings.EqualFold(w, x) {
				return true
			}
		}
	}
	return false
}

// French tags in release names; matched case-sensitively in upper case, so a
// title word such as "The French Dispatch" isn't mistaken for one.
var frenchTags = map[string]bool{"FRENCH": true, "TRUEFRENCH": true, "VFF": true, "VFQ": true, "VF": true, "VF2": true}

// isUnwanted drops Russian releases and French-only ones (French subtitles
// such as VOSTFR, or a French dub without other audio).
func isUnwanted(s Stream) bool {
	if isRussian(s) {
		return true
	}
	title, _ := s["title"].(string)
	words := strings.FieldsFunc(title, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	multi, french := false, false
	for _, w := range words {
		switch u := strings.ToUpper(w); {
		case u == "VOSTFR" || u == "VOST" || u == "SUBFRENCH":
			return true
		case u == "MULTI" || u == "DUAL":
			multi = true
		case frenchTags[w]:
			french = true
		}
	}
	if french && !multi {
		return true
	}
	// Torrentio's language flags: French alone means no other audio.
	var flags []string
	rs := []rune(title)
	for i := 0; i+1 < len(rs); i++ {
		if isRegional(rs[i]) && isRegional(rs[i+1]) {
			flags = append(flags, string(rs[i:i+2]))
			i++
		}
	}
	return len(flags) > 0 && !multi && allEqual(flags, "🇫🇷")
}

func isRegional(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

func allEqual(xs []string, v string) bool {
	for _, x := range xs {
		if x != v {
			return false
		}
	}
	return true
}
