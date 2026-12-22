package main

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

type jackettResult struct {
	Title     string
	Seeders   int
	Size      int64
	InfoHash  string
	MagnetUri string
	Link      string
	Tracker   string
}

type metaInfo struct{ name, year string }

type jackett struct {
	base, key, cinemeta string
	client              *http.Client
	mu                  sync.Mutex
	cache               map[string]cached
	meta                map[string]metaInfo
}

func newJackett(cfg Config) *jackett {
	if cfg.JackettKey == "" || cfg.JackettURL == "" {
		return nil
	}
	return &jackett{
		base:     strings.TrimRight(cfg.JackettURL, "/"),
		key:      cfg.JackettKey,
		cinemeta: strings.TrimRight(cfg.CinemetaURL, "/"),
		client:   &http.Client{Timeout: 20 * time.Second},
		cache:    map[string]cached{},
		meta:     map[string]metaInfo{},
	}
}

// parseID splits a Stremio id into the IMDb id and, for series, season and episode.
func parseID(id string) (imdb string, season, episode int) {
	parts := strings.Split(id, ":")
	imdb = parts[0]
	if len(parts) == 3 {
		season, _ = strconv.Atoi(parts[1])
		episode, _ = strconv.Atoi(parts[2])
	}
	return
}

// episodeTag is the SxxEyy hint added to play links of series streams.
func episodeTag(typ, id string) string {
	if typ != "series" {
		return ""
	}
	if _, s, e := parseID(id); s > 0 && e > 0 {
		return fmt.Sprintf("S%02dE%02d", s, e)
	}
	return ""
}

var yearRe = regexp.MustCompile(`\d{4}`)

func (j *jackett) lookup(ctx context.Context, typ, imdb string) (metaInfo, error) {
	j.mu.Lock()
	m, ok := j.meta[imdb]
	j.mu.Unlock()
	if ok {
		return m, nil
	}
	var body struct {
		Meta struct {
			Name, Year, ReleaseInfo string
		} `json:"meta"`
	}
	if err := j.getJSON(ctx, j.cinemeta+"/meta/"+typ+"/"+imdb+".json", &body); err != nil {
		return m, err
	}
	if body.Meta.Name == "" {
		return m, fmt.Errorf("cinemeta: no name for %s", imdb)
	}
	m = metaInfo{name: body.Meta.Name, year: yearRe.FindString(body.Meta.Year + " " + body.Meta.ReleaseInfo)}
	j.mu.Lock()
	j.meta[imdb] = m
	j.mu.Unlock()
	return m, nil
}

func (j *jackett) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := j.client.Do(req)
	if err != nil {
		// The URL carries the API key; keep it out of the logs.
		if ue, ok := err.(*url.Error); ok {
			ue.URL = strings.SplitN(ue.URL, "?", 2)[0]
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", strings.SplitN(u, "?", 2)[0], resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(v)
}

func (j *jackett) search(ctx context.Context, q, cat string) ([]jackettResult, error) {
	v := url.Values{"apikey": {j.key}, "Query": {q}, "Category[]": {cat}}
	var body struct{ Results []jackettResult }
	err := j.getJSON(ctx, j.base+"/api/v2.0/indexers/all/results?"+v.Encode(), &body)
	return body.Results, err
}

// fetch returns Jackett results for a title as Torrentio-shaped streams.
func (j *jackett) fetch(ctx context.Context, typ, id string) ([]Stream, error) {
	key := typ + "/" + id
	j.mu.Lock()
	c, ok := j.cache[key]
	j.mu.Unlock()
	if ok && time.Since(c.at) < streamTTL {
		return c.streams, nil
	}
	imdb, season, episode := parseID(id)
	m, err := j.lookup(ctx, typ, imdb)
	if err != nil {
		return nil, err
	}
	name := normalize(m.name)
	var queries []string
	cat := "2000"
	if typ == "series" {
		cat = "5000"
		queries = []string{fmt.Sprintf("%s S%02dE%02d", name, season, episode), fmt.Sprintf("%s S%02d", name, season)}
	} else {
		queries = []string{strings.TrimSpace(name + " " + m.year)}
	}
	results := make([][]jackettResult, len(queries))
	errs := make([]error, len(queries))
	var wg sync.WaitGroup
	for i, q := range queries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = j.search(ctx, q, cat)
		}()
	}
	wg.Wait()
	out := []Stream{}
	seen := map[string]bool{}
	failed := 0
	for i := range queries {
		if errs[i] != nil {
			failed++
			continue
		}
		for _, r := range results[i] {
			h := hashFromResult(r)
			if h == "" || seen[h] || !relevant(r.Title, name, m.year, typ, season, episode) {
				continue
			}
			seen[h] = true
			out = append(out, Stream{
				"name":     "Jackett",
				"title":    fmt.Sprintf("%s\n👤 %d 💾 %s ⚙️ %s", r.Title, r.Seeders, humanSize(r.Size), r.Tracker),
				"infoHash": h,
			})
		}
	}
	if failed == len(queries) {
		return nil, errs[0]
	}
	j.mu.Lock()
	j.cache[key] = cached{time.Now(), out}
	j.mu.Unlock()
	return out, nil
}

// normalize lowercases nothing but strips punctuation, so "Dexter: Resurrection"
// becomes "Dexter Resurrection", the form release names use.
func normalize(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	}), " ")
}

func words(s string) string {
	return " " + strings.ToLower(strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")) + " "
}

func relevant(title, name, year, typ string, season, episode int) bool {
	if !strings.Contains(words(title), words(name)) {
		return false
	}
	if typ == "series" {
		return matchesEpisode(title, season, episode)
	}
	return year == "" || strings.Contains(words(title), " "+year+" ")
}

var (
	epRe     = regexp.MustCompile(`(?i)s(\d{1,2})[ ._]?e(\d{1,3})(?:[-–]e?(\d{1,3}))?`)
	seasonRe = regexp.MustCompile(`(?i)\b(?:s|season[ ._]?)(\d{1,2})(?:[-–](?:s|season[ ._]?)?(\d{1,2}))?\b`)
)

// matchesEpisode accepts a release of exactly that episode, an episode range
// covering it, or a pack of the whole season.
func matchesEpisode(title string, season, episode int) bool {
	if eps := epRe.FindAllStringSubmatch(title, -1); len(eps) > 0 {
		for _, m := range eps {
			s, _ := strconv.Atoi(m[1])
			from, _ := strconv.Atoi(m[2])
			to := from
			if m[3] != "" {
				to, _ = strconv.Atoi(m[3])
			}
			if s == season && episode >= from && episode <= to {
				return true
			}
		}
		return false
	}
	for _, m := range seasonRe.FindAllStringSubmatch(title, -1) {
		from, _ := strconv.Atoi(m[1])
		to := from
		if m[2] != "" {
			to, _ = strconv.Atoi(m[2])
		}
		if season >= from && season <= to {
			return true
		}
	}
	return false
}

// exactEpisode reports whether a file name is that one episode.
func exactEpisode(name string, season, episode int) bool {
	for _, m := range epRe.FindAllStringSubmatch(name, -1) {
		s, _ := strconv.Atoi(m[1])
		e, _ := strconv.Atoi(m[2])
		if s == season && e == episode && m[3] == "" {
			return true
		}
	}
	return false
}

var tagRe = regexp.MustCompile(`^S(\d{1,3})E(\d{1,4})$`)

// pickFileFor chooses the file to stream: idx when valid, else the largest
// file matching the episode hint (SxxEyy), else the largest file.
func pickFileFor(paths []string, lengths []int64, idx int, ep string) int {
	if idx >= 0 && idx < len(lengths) {
		return idx
	}
	if m := tagRe.FindStringSubmatch(ep); m != nil {
		s, _ := strconv.Atoi(m[1])
		e, _ := strconv.Atoi(m[2])
		best := -1
		for i, p := range paths {
			if exactEpisode(p, s, e) && (best < 0 || lengths[i] > lengths[best]) {
				best = i
			}
		}
		if best >= 0 {
			return best
		}
	}
	return pickFile(lengths, -1)
}

func hashFromResult(r jackettResult) string {
	if h := strings.ToLower(r.InfoHash); hashRe.MatchString(h) {
		return h
	}
	const p = "urn:btih:"
	i := strings.Index(strings.ToLower(r.MagnetUri), p)
	if i < 0 {
		return ""
	}
	h := r.MagnetUri[i+len(p):]
	if j := strings.IndexByte(h, '&'); j >= 0 {
		h = h[:j]
	}
	if hashRe.MatchString(h) {
		return strings.ToLower(h)
	}
	if len(h) == 32 {
		if b, err := base32.StdEncoding.DecodeString(strings.ToUpper(h)); err == nil && len(b) == 20 {
			return hex.EncodeToString(b)
		}
	}
	return ""
}

func humanSize(n int64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
}
