package main

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Resolution groups shown, in display order.
var groups = []string{"4k", "1080p", "720p"}

var (
	seedRe    = regexp.MustCompile(`👤\s*(\d+)`)
	nameResRe = regexp.MustCompile(`(?i)\b(4k|\d{3,4}p)\b`)
	subWords  = map[string]bool{"sub": true, "subs": true, "esub": true, "esubs": true, "subbed": true,
		"subtitle": true, "subtitles": true, "multisub": true, "multisubs": true}
	audioWords = map[string]bool{"multi": true, "dual": true}
)

// resolution maps a stream to "4k", "1080p", "720p" or "" (anything else).
// Torrentio's name line wins; the title is only consulted when it has none.
func resolution(s Stream) string {
	name, _ := s["name"].(string)
	if m := nameResRe.FindString(name); m != "" {
		return normRes(m)
	}
	title, _ := s["title"].(string)
	t := strings.ToLower(title)
	switch {
	case strings.Contains(t, "2160p") || strings.Contains(t, "4k") || strings.Contains(t, "uhd"):
		return "4k"
	case strings.Contains(t, "1080p"):
		return "1080p"
	case strings.Contains(t, "720p"):
		return "720p"
	}
	return ""
}

func normRes(m string) string {
	switch m = strings.ToLower(m); m {
	case "4k", "2160p":
		return "4k"
	case "1080p", "720p":
		return m
	}
	return ""
}

func seeders(title string) int {
	if m := seedRe.FindStringSubmatch(title); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

// extras scores what a release says it bundles: subtitles, multiple audio
// tracks, and one point per language flag.
func extras(title string) int {
	n := 0
	words := strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	var subs, audio bool
	for _, w := range words {
		subs = subs || subWords[w]
		audio = audio || audioWords[w]
	}
	if subs {
		n++
	}
	if audio {
		n++
	}
	flags := 0
	for _, r := range title {
		if r >= 0x1F1E6 && r <= 0x1F1FF { // regional indicator; a flag is two
			flags++
		}
	}
	return n + flags/2
}

// bracket keeps the best `per` streams of each resolution group, ranked by
// local (already downloaded) first, then seeders, then extras, and returns them most seeded first. Other resolutions are dropped.
// When none of the kept ones is multi-audio, the best multi-audio release of
// the group is kept as well.
func bracket(in []Stream, per int) []Stream {
	by := map[string][]Stream{}
	for _, s := range in {
		if r := resolution(s); r != "" {
			by[r] = append(by[r], s)
		}
	}
	out := []Stream{}
	for _, g := range groups {
		ss := by[g]
		sort.SliceStable(ss, func(i, j int) bool {
			li, _ := ss[i]["_local"].(bool)
			lj, _ := ss[j]["_local"].(bool)
			if li != lj {
				return li
			}
			ti, _ := ss[i]["title"].(string)
			tj, _ := ss[j]["title"].(string)
			if a, b := seeders(ti), seeders(tj); a != b {
				return a > b
			}
			return extras(ti) > extras(tj)
		})
		if len(ss) > per {
			keep := ss[:per:per]
			if !anyMulti(keep) {
				for _, s := range ss[per:] {
					if isMulti(s) {
						keep = append(keep, s)
						break
					}
				}
			}
			ss = keep
		}
		out = append(out, ss...)
	}
	// Whatever the resolution, the most seeded release comes first; a release
	// already on disk plays at once, so it goes above all of them.
	sort.SliceStable(out, func(i, j int) bool {
		li, _ := out[i]["_local"].(bool)
		lj, _ := out[j]["_local"].(bool)
		if li != lj {
			return li
		}
		ti, _ := out[i]["title"].(string)
		tj, _ := out[j]["title"].(string)
		return seeders(ti) > seeders(tj)
	})
	for _, s := range out {
		delete(s, "_local")
	}
	return out
}

func isMulti(s Stream) bool {
	t, _ := s["title"].(string)
	return hasWord(t, "MULTI", "DUAL")
}

func anyMulti(ss []Stream) bool {
	for _, s := range ss {
		if isMulti(s) {
			return true
		}
	}
	return false
}
