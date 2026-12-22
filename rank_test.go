package main

import (
	"reflect"
	"strings"
	"testing"
)

func st(name, title string) Stream { return Stream{"name": name, "title": title} }

func titles(ss []Stream) []string {
	out := []string{}
	for _, s := range ss {
		out = append(out, s["title"].(string))
	}
	return out
}

func TestResolution(t *testing.T) {
	for _, c := range []struct{ name, title, want string }{
		{"Torrentio\n4k HDR", "x", "4k"},
		{"Torrentio\n4k DV | HDR", "x", "4k"},
		{"Torrentio\n1080p", "x", "1080p"},
		{"Torrentio\n720p", "x", "720p"},
		{"Torrentio\nWEB-DL", "Show 2160p WEB", "4k"},
		{"Torrentio\nWEB-DL", "Show.1080p.WEB", "1080p"},
		{"Torrentio\n480p", "x", ""},
		{"Torrentio\nWEB-DL", "Show WEBRip", ""},
	} {
		if got := resolution(st(c.name, c.title)); got != c.want {
			t.Errorf("%q/%q = %q, want %q", c.name, c.title, got, c.want)
		}
	}
}

func TestExtras(t *testing.T) {
	for _, c := range []struct {
		title string
		want  int
	}{
		{"Show 1080p\n👤 5", 0},
		{"Show 1080p ESub\n👤 5", 1},
		{"Show 1080p MULTi Subs\n🇬🇧 / 🇫🇷 / 🇩🇪", 5}, // multi-audio + subs + 3 languages
		{"Show 1080p Dual Audio\n🇬🇧 / 🇪🇸", 3},
	} {
		if got := extras(c.title); got != c.want {
			t.Errorf("extras(%q) = %d, want %d", c.title, got, c.want)
		}
	}
}

func TestBracket(t *testing.T) {
	in := []Stream{
		st("Torrentio\n1080p", "A\n👤 100"),
		st("Torrentio\n4k", "K1\n👤 5"),
		st("Torrentio\n1080p", "B subs\n👤 100"),
		st("Torrentio\n1080p", "C\n👤 300"),
		st("Torrentio\n720p", "S\n👤 1"),
		st("Torrentio\n480p", "low\n👤 999"),
		st("Torrentio\n4k", "K2\n👤 50"),
		st("Torrentio\n4k", "K3\n👤 7"),
		st("Torrentio\nWEB-DL", "unknown\n👤 999"),
	}
	want := []string{"C\n👤 300", "B subs\n👤 100", "K2\n👤 50", "K3\n👤 7", "S\n👤 1"}
	if got := titles(bracket(in, 2)); !reflect.DeepEqual(got, want) {
		t.Errorf("bracket =\n%q\nwant\n%q", got, want)
	}
}

func TestBracketKeepsBestMulti(t *testing.T) {
	mk := func(title string) Stream { return Stream{"name": "Torrentio\n4k", "title": title} }
	in := []Stream{
		mk("A 2160p\n👤 1500"),
		mk("B 2160p\n👤 900"),
		mk("C 2160p\n👤 700"),
		mk("The.Odyssey.2026.2160p.REMUX.DV.MULTi.DTS-BTM\n👤 633\nMulti Audio / 🇬🇧 / 🇫🇷"),
		mk("E 2160p MULTi\n👤 100"),
	}
	out := bracket(in, 2)
	var got []string
	for _, s := range out {
		got = append(got, strings.SplitN(s["title"].(string), "\n", 2)[0])
	}
	want := []string{"A 2160p", "B 2160p", "The.Odyssey.2026.2160p.REMUX.DV.MULTi.DTS-BTM"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q, want %q", got, want)
	}
	// a multi release already in the top 2 adds nothing
	out = bracket([]Stream{mk("X 2160p MULTi\n👤 9"), mk("Y 2160p\n👤 5"), mk("Z 2160p\n👤 1")}, 2)
	if len(out) != 2 {
		t.Errorf("multi already in top 2: got %d streams", len(out))
	}
}

func TestBracketOrdersBySeeders(t *testing.T) {
	mk := func(name, title string) Stream { return Stream{"name": "Torrentio\n" + name, "title": title} }
	in := []Stream{
		mk("4k", "A 2160p\n👤 50"),
		mk("1080p", "B 1080p\n👤 6000"),
		mk("720p", "C 720p\n👤 900"),
		mk("4k", "D 2160p\n👤 1500"),
	}
	in = append(in, Stream{"name": "Torrentio\n720p", "title": "L 720p\n👤 1", "_local": true})
	var got []string
	for _, s := range bracket(in, 2) {
		got = append(got, strings.SplitN(s["title"].(string), "\n", 2)[0])
	}
	if want := "L 720p|B 1080p|D 2160p|C 720p|A 2160p"; strings.Join(got, "|") != want {
		t.Errorf("order = %q, want %q", strings.Join(got, "|"), want)
	}
}
