package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// segmentSeconds is the length of one HLS segment.
const segmentSeconds = 6

// segmentVersion names the current segment encoding (see webHLS). Segments
// kept on disk under another version are deleted.
const segmentVersion = "4"

// Transcoder turns a video file reachable over HTTP into browser-playable
// HLS: its format, and an encoder that writes H.264/AAC MPEG-TS segments
// <n>.ts into dir from segment firstSeg on, up to but not including stop (to
// the end when stop < 0), in quality q. A segment file appears only once it is complete.
// Encode runs until it is done or ctx ends. hdr is the source's mediaInfo.HDR.
type Transcoder interface {
	Probe(ctx context.Context, src string) (mediaInfo, error)
	Encode(ctx context.Context, src, hdr string, q quality, firstSeg, stop int, dir string) error
}

// ffmpeg is the Transcoder backed by the ffmpeg and ffprobe binaries.
// vaapi is the GPU render device it encodes on; empty means the CPU.
type ffmpeg struct {
	ffmpeg, ffprobe, vaapi string
	tonemaps               bool
	hdr                    string  // this run's HDR transfer curve to convert from
	q                      quality // and its quality
}

// findFFmpeg returns the FFmpeg transcoder, or nil when it is not installed.
// It encodes on the GPU when one works with VAAPI, unless HW_ACCEL=off.
func findFFmpeg() Transcoder {
	fp, err1 := exec.LookPath("ffmpeg")
	pp, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		return nil
	}
	f := ffmpeg{ffmpeg: fp, ffprobe: pp}
	f.tonemaps = f.canTonemap()
	if os.Getenv("HW_ACCEL") != "off" {
		f.vaapi = f.findVAAPI()
	}
	if f.vaapi != "" {
		log.Printf("ffmpeg: encoding on the GPU (%s)", f.vaapi)
	} else {
		log.Printf("ffmpeg: encoding on the CPU")
	}
	return f
}

// findVAAPI returns the first render device that encodes a short test clip
// with the same filters the real runs use.
func (f ffmpeg) findVAAPI() string {
	devs, _ := filepath.Glob("/dev/dri/renderD*")
	for _, d := range devs {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		out, err := exec.CommandContext(ctx, f.ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin",
			"-init_hw_device", "vaapi=va:"+d, "-filter_hw_device", "va",
			"-f", "lavfi", "-i", "testsrc2=s=320x240:d=1",
			"-vf", "format=nv12,hwupload,"+vaapiScale(qualities[0]), "-c:v", "h264_vaapi", "-bf", "0", "-f", "null", "-").CombinedOutput()
		cancel()
		if err == nil {
			return d
		}
		log.Printf("ffmpeg: %s cannot encode: %v: %s", d, err, strings.TrimSpace(string(out)))
	}
	return ""
}

func vaapiScale(q quality) string { return "scale_vaapi=" + q.fit() + ":format=nv12" }

// tonemap turns HDR colours into the ordinary ones H.264 players expect;
// without it they look washed out. in is the video's HDR transfer curve.
func tonemap(in string) string {
	// zscale refuses to convert to or from colours that are not fully tagged.
	return "setparams=range=tv:color_primaries=bt2020:color_trc=" + in + ":colorspace=bt2020nc," +
		"zscale=t=linear:npl=100,format=gbrpf32le," +
		"zscale=p=bt709,tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv"
}

// canTonemap reports whether this FFmpeg has the filters for it.
func (f ffmpeg) canTonemap() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, f.ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin",
		"-f", "lavfi", "-i", "testsrc2=s=320x240:d=0.2", "-vf", "format=yuv420p10le,"+tonemap("smpte2084")+",format=yuv420p",
		"-f", "null", "-").CombinedOutput()
	if err != nil {
		log.Printf("ffmpeg: HDR video will look washed out: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return err == nil
}

func (f ffmpeg) Encode(ctx context.Context, src, hdr string, q quality, firstSeg, stop int, dir string) error {
	f.q = q
	if f.tonemaps {
		f.hdr = hdr
	}
	// The muxer needs a playlist; the server writes its own, so this one is
	// thrown away.
	pl, err := os.CreateTemp("", "hls-*.m3u8")
	if err != nil {
		return err
	}
	pl.Close()
	defer os.Remove(pl.Name())
	if f.vaapi != "" {
		err := f.run(ctx, f.args(src, firstSeg, stop, dir, pl.Name(), f.vaapi))
		if err == nil || ctx.Err() != nil {
			return nil
		}
		// Some files the GPU cannot decode; finish this run on the CPU.
		for firstSeg != stop && haveSeg(dir, firstSeg) {
			firstSeg++
		}
		log.Printf("ffmpeg: GPU encoding failed, segment %d on goes to the CPU: %v", firstSeg, err)
		if firstSeg == stop {
			return nil
		}
	}
	return f.run(ctx, f.args(src, firstSeg, stop, dir, pl.Name(), ""))
}

func (f ffmpeg) run(ctx context.Context, args []string) error {
	cmd := exec.CommandContext(ctx, f.ffmpeg, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// args is the FFmpeg command line that encodes segments firstSeg up to stop
// into dir, on the VAAPI device vaapi or, when it is empty, on the CPU.
func (f ffmpeg) args(src string, firstSeg, stop int, dir, playlist, vaapi string) []string {
	ss := strconv.Itoa(firstSeg * segmentSeconds)
	a := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	scaleGPU, scaleCPU := vaapiScale(f.q), "scale="+f.q.fit()+","
	if f.hdr != "" {
		// The GPU decodes, shrinks and encodes; the colours are done on the CPU
		// in between, on the smaller picture.
		scaleGPU = "scale_vaapi=" + f.q.fit() + ":format=p010,hwdownload,format=p010le,format=yuv420p10le," +
			tonemap(f.hdr) + ",format=yuv420p,format=nv12,hwupload"
		scaleCPU += tonemap(f.hdr) + ","
	}
	if vaapi != "" {
		if f.hdr != "" {
			a = append(a, "-init_hw_device", "vaapi=va:"+vaapi, "-filter_hw_device", "va")
		}
		a = append(a, "-hwaccel", "vaapi", "-hwaccel_device", vaapi, "-hwaccel_output_format", "vaapi")
	}
	a = append(a, "-ss", ss, "-i", src, "-map", "0:v:0", "-map", "0:a:0?", "-sn", "-dn")
	kbit := func(n int) string { return strconv.Itoa(n) + "k" }
	if vaapi != "" {
		a = append(a, "-vf", scaleGPU,
			"-c:v", "h264_vaapi", "-rc_mode", "VBR", "-b:v", kbit(f.q.Rate), "-maxrate", kbit(f.q.Max), "-bufsize", kbit(f.q.Max),
			"-profile:v", "high")
	} else {
		a = append(a, "-vf", scaleCPU+"format=yuv420p",
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "22", "-maxrate", kbit(f.q.Max), "-bufsize", kbit(f.q.Max),
			"-profile:v", "high", "-level", "4.1", "-sc_threshold", "0")
	}
	// One continuous run keeps timestamps in order across segments; keyframes
	// are forced on the 6 s grid so segment n always starts at n*6 s. No
	// B-frames: decode time equals presentation time, so a run started at a
	// seek never reaches back before its first segment.
	a = append(a, "-bf", "0", "-force_key_frames", "expr:gte(t,n_forced*"+strconv.Itoa(segmentSeconds)+")",
		// AAC's 1024-sample priming starts 21 ms early; delay the audio by that
		// much so nothing lands before the run's first segment either.
		"-af", "aresample=48000,asetpts=PTS+1024/48000/TB",
		"-c:a", "aac", "-ac", "2", "-b:a", "160k", "-ar", "48000",
		"-output_ts_offset", ss, "-muxdelay", "0")
	if stop >= 0 {
		a = append(a, "-t", strconv.Itoa((stop-firstSeg)*segmentSeconds))
	}
	// temp_file writes each segment as <n>.ts.tmp and renames it when done.
	return append(a, "-f", "hls", "-hls_time", strconv.Itoa(segmentSeconds), "-hls_list_size", "0",
		"-hls_playlist_type", "event", "-hls_flags", "temp_file", "-start_number", strconv.Itoa(firstSeg),
		"-hls_segment_filename", filepath.Join(dir, "%d.ts"), playlist)
}

// hlsSource is the add-on's own play link for a file, read over loopback.
func (a *addon) hlsSource(hash string, idx int, ep string) string {
	src := "http://127.0.0.1:" + a.cfg.Port + "/" + url.PathEscape(a.cfg.Token) + "/play/" + hash + "/" + strconv.Itoa(idx) + "/video"
	if ep != "" {
		src += "?ep=" + ep
	}
	return src
}

// webHLS serves /web/hls/<hash>/<idx>/index.m3u8 and its <n>.ts segments:
// the file transcoded to H.264/AAC for the browser, seekable. Under
// /<token>/hls/ it does the same for devices that can't play the original.
func (a *addon) webHLS(w http.ResponseWriter, r *http.Request) {
	hash := strings.ToLower(r.PathValue("hash"))
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if !hashRe.MatchString(hash) || err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if a.transcoder == nil {
		http.Error(w, "transcoding needs ffmpeg", http.StatusServiceUnavailable)
		return
	}
	file := r.PathValue("file")
	seg := -1
	if n, ok := strings.CutSuffix(file, ".ts"); ok {
		if seg, err = strconv.Atoi(n); err != nil || seg < 0 {
			http.NotFound(w, r)
			return
		}
	} else if file != "index.m3u8" {
		http.NotFound(w, r)
		return
	}
	ep := r.URL.Query().Get("ep")
	if !tagRe.MatchString(ep) {
		ep = ""
	}
	src := a.hlsSource(hash, idx, ep)
	media, err := a.probe(r.Context(), src)
	if err != nil {
		log.Printf("hls %s/%d: %v", hash, idx, err)
		http.Error(w, "could not read the video", http.StatusBadGateway)
		return
	}
	q, named := askedQuality(r)
	if id, _ := a.devices.identify(r, a.local.atHome); seg < 0 && !named && isAway(id) {
		q = a.devices.mostFor(appOf(id))
		named = q != qualities[0]
	}
	if seg < 0 && r.URL.Query().Get("q") == "" && a.adapts(r) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-cache")
		io.WriteString(w, masterPlaylist(media.Width, media.Height, q.Height, ep))
		return
	}
	total := media.Duration
	count := int(math.Ceil(total / segmentSeconds))
	if seg < 0 {
		// v changes whenever segments are encoded differently, so browsers
		// never reuse a copy they kept from an older build.
		query := "?v=" + segmentVersion
		if named {
			query += "&q=" + strconv.Itoa(q.Height)
		}
		if ep != "" {
			query += "&ep=" + ep
		}
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n", segmentSeconds)
		for i := 0; i < count; i++ {
			fmt.Fprintf(&b, "#EXTINF:%.3f,\n%d.ts%s\n", math.Min(segmentSeconds, total-float64(i*segmentSeconds)), i, query)
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-cache")
		io.WriteString(w, b.String())
		return
	}
	if seg >= count {
		http.NotFound(w, r)
		return
	}
	path, err := a.hlsSegment(hlsVideo{hash + "/" + strconv.Itoa(idx) + "/" + ep, a.hlsDir(hash, idx, ep, q), src, media.HDR, q}, seg, count, r.Context())
	if err != nil {
		if r.Context().Err() == nil {
			log.Printf("hls %s/%d seg %d: %v", hash, idx, seg, err)
			http.Error(w, "transcoding failed", http.StatusBadGateway)
		}
		return
	}
	what := "H.264, converted"
	if named {
		what = fmt.Sprintf("H.264 %dp, converted", q.Height)
	}
	if media.Format.Codec != "" {
		what += " from " + media.Format.String()
	}
	id, _ := a.devices.identify(r, a.local.atHome)
	a.devices.sent(id, what)
	a.watched(r, hash, idx, ep, "", what)
	w.Header().Set("Content-Type", "video/mp2t")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, path)
}

// hlsDir is where a video's segments of one quality are kept between plays.
func (a *addon) hlsDir(hash string, idx int, ep string, q quality) string {
	name := hash + "-" + strconv.Itoa(idx)
	if ep != "" {
		name += "-" + ep
	}
	if q != qualities[0] {
		name += fmt.Sprintf("-%dp", q.Height)
	}
	return filepath.Join(a.cfg.DataDir, "hls", segmentVersion, name)
}

func segPath(dir string, n int) string { return filepath.Join(dir, strconv.Itoa(n)+".ts") }

func haveSeg(dir string, n int) bool {
	_, err := os.Stat(segPath(dir, n))
	return err == nil
}

// hlsVideo is a video to convert to one quality.
type hlsVideo struct {
	key           string // names the file, whatever the quality
	dir, src, hdr string
	q             quality
}

// run is the key of the video's encoder.
func (v hlsVideo) run() string { return fmt.Sprintf("%s/%dp", v.key, v.q.Height) }

// hlsRun is one running encoder for a video, from segment first up to stop.
type hlsRun struct {
	first, stop int    // stop < 0: to the end
	video       string // hlsVideo.key
	cancel      context.CancelFunc
	done        chan struct{}
	err         error
	last        time.Time // last segment request
}

func (run *hlsRun) finished() bool {
	select {
	case <-run.done:
		return true
	default:
		return false
	}
}

// top is the last segment of the unbroken stretch on disk from the run's
// first segment, looking no further than limit.
func (run *hlsRun) top(dir string, limit int) int {
	n := run.first
	for n <= limit && haveSeg(dir, n) {
		n++
	}
	return n - 1
}

// hlsAhead is how far past the encoder a request may be before the encoder
// restarts there (a seek) instead of the request waiting for it. It is also
// how far ahead of a cached segment the encoder fills gaps.
const hlsAhead = 10

// hlsSegment returns the file of segment n of count. A segment already on
// disk is served at once; otherwise the video's encoder is started or moved
// and the request waits for it. Either way the encoder keeps filling the
// next hlsAhead segments, so playback does not stall where the cache ends.
func (a *addon) hlsSegment(v hlsVideo, n, count int, ctx context.Context) (string, error) {
	key, dir := v.run(), v.dir
	a.hlsOnce.Do(func() { go a.reapHLS() })
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	deadline := time.Now().Add(3 * time.Minute)
	restarted := false
	for {
		cached := haveSeg(dir, n)
		want := n
		if cached {
			want = -1
			for i := n + 1; i < min(count, n+1+hlsAhead); i++ {
				if !haveSeg(dir, i) {
					want = i
					break
				}
			}
		}
		a.hlsMu.Lock()
		run := a.runs[key]
		if run != nil {
			run.last = time.Now()
		}
		if !cached && run != nil && run.finished() && restarted {
			err := run.err
			a.hlsMu.Unlock()
			if err == nil {
				err = fmt.Errorf("encoder stopped before segment %d", n)
			}
			return "", err
		}
		if want >= 0 && (run == nil || run.finished() || want < run.first ||
			(run.stop >= 0 && want >= run.stop) || want > run.top(dir, want)+hlsAhead) {
			if run != nil {
				run.cancel()
			}
			log.Printf("hls %s: encoding from segment %d", key, want)
			run = a.startHLS(v, want, count)
			a.runs[key] = run
			restarted = !cached
		}
		a.hlsMu.Unlock()
		if cached {
			now := time.Now()
			os.Chtimes(segPath(dir, n), now, now) // recently watched is evicted last
			return segPath(dir, n), nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("segment %d not ready in time", n)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// startHLS starts an encoder at segment n that stops at the next segment
// already on disk. The caller holds hlsMu.
func (a *addon) startHLS(v hlsVideo, n, count int) *hlsRun {
	stop := -1
	for i := n + 1; i < count; i++ {
		if haveSeg(v.dir, i) {
			stop = i
			break
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &hlsRun{first: n, stop: stop, video: v.key, cancel: cancel, done: make(chan struct{}), last: time.Now()}
	go func() {
		run.err = a.transcoder.Encode(ctx, v.src, v.hdr, v.q, n, stop, v.dir)
		close(run.done)
	}()
	return run
}

// reapHLS stops encoders nobody has asked for a segment from in a while and
// keeps the segment cache within its size.
func (a *addon) reapHLS() {
	for range time.Tick(30 * time.Second) {
		a.stopIdleHLS(time.Now())
		a.pruneHLS(a.cfg.HLSCacheBytes)
	}
}

// stopIdleHLS stops encoders nobody needs: sooner for a quality whose player
// went on in another one.
func (a *addon) stopIdleHLS(now time.Time) {
	a.hlsMu.Lock()
	defer a.hlsMu.Unlock()
	newest := map[string]time.Time{}
	for _, run := range a.runs {
		if run.last.After(newest[run.video]) {
			newest[run.video] = run.last
		}
	}
	for k, run := range a.runs {
		limit := 2 * time.Minute
		if newest[run.video].Sub(run.last) > 20*time.Second {
			limit = 20 * time.Second
		}
		if now.Sub(run.last) > limit {
			run.cancel()
			delete(a.runs, k)
		}
	}
}

// pruneHLS deletes segments of older encodings, leftovers of interrupted
// encoders, and then the least recently watched segments until the cache
// fits in limit bytes.
func (a *addon) pruneHLS(limit int64) {
	root := filepath.Join(a.cfg.DataDir, "hls")
	if es, err := os.ReadDir(root); err == nil {
		for _, e := range es {
			if e.Name() != segmentVersion {
				os.RemoveAll(filepath.Join(root, e.Name()))
			}
		}
	}
	type seg struct {
		path string
		size int64
		mod  time.Time
	}
	var segs []seg
	var total int64
	filepath.WalkDir(filepath.Join(root, segmentVersion), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if strings.HasSuffix(p, ".tmp") {
			if time.Since(fi.ModTime()) > 10*time.Minute {
				os.Remove(p)
			}
			return nil
		}
		segs = append(segs, seg{p, fi.Size(), fi.ModTime()})
		total += fi.Size()
		return nil
	})
	if total <= limit {
		return
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].mod.Before(segs[j].mod) })
	removed := 0
	for _, s := range segs {
		if total <= limit {
			break
		}
		if os.Remove(s.path) == nil {
			total -= s.size
			removed++
		}
	}
	log.Printf("hls cache: removed %d old segments", removed)
}

// stopHLS stops every encoder and waits for them to exit.
func (a *addon) stopHLS() {
	a.hlsMu.Lock()
	var runs []*hlsRun
	for k, run := range a.runs {
		run.cancel()
		runs = append(runs, run)
		delete(a.runs, k)
	}
	a.hlsMu.Unlock()
	for _, run := range runs {
		<-run.done
	}
}
