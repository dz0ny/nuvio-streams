package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// format is what a player must decode to show a video.
type format struct {
	Codec string `json:"codec"` // FFmpeg's name: h264, hevc, av1, ...
	Ten   bool   `json:"ten,omitempty"`
	UHD   bool   `json:"uhd,omitempty"`
	DV    bool   `json:"dv,omitempty"`
}

// within reports whether f asks no more of a player than g does.
func (f format) within(g format) bool {
	return f.Codec == g.Codec && (!f.Ten || g.Ten) && (!f.UHD || g.UHD) && (!f.DV || g.DV)
}

// basic is the format conversions produce, which every player shows.
func (f format) basic() bool { return f == format{Codec: "h264"} }

func (f format) String() string {
	s := map[string]string{"h264": "H.264", "hevc": "H.265", "av1": "AV1", "vp9": "VP9", "mpeg4": "MPEG-4",
		"mpeg2video": "MPEG-2", "vc1": "VC-1"}[f.Codec]
	if s == "" {
		s = strings.ToUpper(f.Codec)
	}
	if f.UHD {
		s = "4K " + s
	}
	if f.Ten {
		s += " 10-bit"
	}
	if f.DV {
		s += " Dolby Vision"
	}
	return s
}

// mediaInfo is what ffprobe says about a file.
type mediaInfo struct {
	Format   format
	Duration float64
	HDR      string // transfer curve of HDR video: smpte2084, arib-std-b67, or ""
	Width    int
	Height   int
}

func (f ffmpeg) Probe(ctx context.Context, src string) (mediaInfo, error) {
	out, err := exec.CommandContext(ctx, f.ffprobe, "-v", "error", "-show_format", "-show_streams", "-of", "json", src).Output()
	if err != nil {
		return mediaInfo{}, fmt.Errorf("ffprobe: %w", err)
	}
	return parseProbe(out)
}

func parseProbe(b []byte) (mediaInfo, error) {
	var p struct {
		Format  struct{ Duration string }
		Streams []struct {
			Type     string `json:"codec_type"`
			Codec    string `json:"codec_name"`
			PixFmt   string `json:"pix_fmt"`
			Transfer string `json:"color_transfer"`
			Width    int
			Height   int
			Disp     map[string]int `json:"disposition"`
			Side     []struct {
				Type string `json:"side_data_type"`
			} `json:"side_data_list"`
		}
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return mediaInfo{}, fmt.Errorf("ffprobe: %w", err)
	}
	d, err := strconv.ParseFloat(p.Format.Duration, 64)
	if err != nil || d <= 0 {
		return mediaInfo{}, fmt.Errorf("ffprobe: no duration in %q", p.Format.Duration)
	}
	m := mediaInfo{Duration: d}
	for _, s := range p.Streams {
		if s.Type != "video" || s.Disp["attached_pic"] == 1 {
			continue
		}
		m.Format = format{Codec: s.Codec, UHD: s.Width > 2048 || s.Height > 1200,
			Ten: strings.Contains(s.PixFmt, "10") || strings.Contains(s.PixFmt, "12")}
		m.Width, m.Height = s.Width, s.Height
		for _, x := range s.Side {
			m.Format.DV = m.Format.DV || strings.HasPrefix(x.Type, "DOVI")
		}
		if s.Transfer == "smpte2084" || s.Transfer == "arib-std-b67" {
			m.HDR = s.Transfer
		} else if m.Format.DV && s.Transfer != "bt709" {
			m.HDR = "smpte2084" // Dolby Vision without a fallback layer says nothing
		}
		break
	}
	return m, nil
}

// probe reads a source's format once and remembers it.
func (a *addon) probe(ctx context.Context, src string) (mediaInfo, error) {
	a.mediaMu.Lock()
	m, ok := a.media[src]
	a.mediaMu.Unlock()
	if ok {
		return m, nil
	}
	// The first probe may wait for the torrent to find peers.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	m, err := a.transcoder.Probe(ctx, src)
	if err != nil {
		return m, err
	}
	a.mediaMu.Lock()
	a.media[src] = m
	a.mediaMu.Unlock()
	return m, nil
}
