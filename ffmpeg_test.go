package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFFmpegArgs(t *testing.T) {
	cpu := strings.Join(ffmpeg{q: qualities[0]}.args("SRC", 3, 7, "/d", "/p.m3u8", ""), " ")
	gpu := strings.Join(ffmpeg{q: qualities[0]}.args("SRC", 3, 7, "/d", "/p.m3u8", "/dev/dri/renderD128"), " ")
	for _, s := range []string{"-c:v libx264", "-maxrate 5600k", "-ss 18 -i SRC", "-t 24", "-start_number 3", "/d/%d.ts", "-bf 0"} {
		if !strings.Contains(cpu, s) {
			t.Errorf("cpu args miss %q: %s", s, cpu)
		}
	}
	for _, s := range []string{"-hwaccel vaapi -hwaccel_device /dev/dri/renderD128 -hwaccel_output_format vaapi -ss 18 -i SRC",
		"scale_vaapi=", "-c:v h264_vaapi", "-b:v 5000k -maxrate 5600k", "-t 24", "-bf 0", "-force_key_frames"} {
		if !strings.Contains(gpu, s) {
			t.Errorf("gpu args miss %q: %s", s, gpu)
		}
	}
	if strings.Contains(gpu, "libx264") || strings.Contains(cpu, "vaapi") {
		t.Error("encoders mixed up")
	}
	if strings.Contains(strings.Join(ffmpeg{q: qualities[0]}.args("SRC", 3, -1, "/d", "/p", ""), " "), " -t ") {
		t.Error("an open-ended run must not be limited")
	}
}

func TestFFmpegTonemapsHDR(t *testing.T) {
	for _, dev := range []string{"", "/dev/dri/renderD128"} {
		sdr := strings.Join(ffmpeg{q: qualities[0]}.args("SRC", 0, -1, "/d", "/p", dev), " ")
		hdr := strings.Join(ffmpeg{hdr: "smpte2084", q: qualities[0]}.args("SRC", 0, -1, "/d", "/p", dev), " ")
		if strings.Contains(sdr, "tonemap") || !strings.Contains(hdr, "tonemap=hable") || !strings.Contains(hdr, "color_trc=smpte2084") {
			t.Errorf("device %q:\n%s\n%s", dev, sdr, hdr)
		}
		if gpu := strings.Contains(hdr, "hwdownload") && strings.Contains(hdr, "hwupload"); gpu != (dev != "") {
			t.Errorf("device %q: %s", dev, hdr)
		}
	}
}

// Runs the real FFmpeg, where there is one (in CI and the image).
func TestRealFFmpegConvertsHDR(t *testing.T) {
	f, ok := findFFmpeg().(ffmpeg)
	if !ok || !f.tonemaps {
		t.Skip("no ffmpeg with zscale")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "in.mkv")
	if out, err := exec.Command(f.ffmpeg, "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=s=2560x1072:r=24:d=8",
		"-vf", "format=yuv420p10le,setparams=range=tv:color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc",
		"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=none", src).CombinedOutput(); err != nil {
		t.Skipf("no test clip: %v %s", err, out)
	}
	m, err := f.Probe(context.Background(), src)
	if err != nil || m.HDR != "smpte2084" || m.Format != (format{Codec: "hevc", Ten: true, UHD: true}) {
		t.Fatalf("probe = %+v %v", m, err)
	}
	if err := f.Encode(context.Background(), src, m.HDR, qualities[0], 0, -1, dir); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(f.ffprobe, "-v", "error", "-select_streams", "v", "-show_entries",
		"stream=codec_name,pix_fmt,width,height,color_transfer", "-of", "csv=p=0", segPath(dir, 0)).Output()
	if got := string(out); err != nil || !strings.Contains(got, "h264") || !strings.Contains(got, "1920,804,yuv420p") || strings.Contains(got, "smpte2084") {
		t.Errorf("segment = %q %v", got, err)
	}
	if !haveSeg(dir, 1) {
		t.Error("second segment missing")
	}
	low := t.TempDir()
	if err := f.Encode(context.Background(), src, m.HDR, qualities[2], 0, -1, low); err != nil {
		t.Fatal(err)
	}
	size := func(d string) string {
		out, _ := exec.Command(f.ffprobe, "-v", "error", "-select_streams", "v", "-show_entries", "stream=width,height,start_pts", "-of", "csv=p=0", segPath(d, 1)).Output()
		line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		return line
	}
	// players go from one quality to another between any two segments
	hi, lo := strings.Split(size(dir), ","), strings.Split(size(low), ",")
	if len(hi) < 3 || len(lo) < 3 || lo[0] != "854" || hi[2] != lo[2] {
		t.Errorf("second segments: %v and %v, want the same start", hi, lo)
	}
}

// A GPU run that fails part-way is finished on the CPU from the first
// segment it did not write.
func TestFFmpegFallsBackToCPU(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	script := `#!/bin/sh
echo "$@" >> ` + log + `
case "$*" in *h264_vaapi*) ;; *) exit 0;; esac
for a in "$@"; do case "$a" in */%d.ts) d=$(dirname "$a");; esac; done
echo x > "$d/5.ts"
exit 1
`
	os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755)
	dir := t.TempDir()
	f := ffmpeg{ffmpeg: filepath.Join(bin, "ffmpeg"), vaapi: "/dev/dri/renderD128"}
	if err := f.Encode(context.Background(), "SRC", "", qualities[0], 5, -1, dir); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	runs := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(runs) != 2 || !strings.Contains(runs[0], "h264_vaapi") || !strings.Contains(runs[1], "libx264") ||
		!strings.Contains(runs[1], "-start_number 6") {
		t.Errorf("runs:\n%s", b)
	}
}
