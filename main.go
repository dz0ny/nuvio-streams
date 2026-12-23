package main

import (
	"context"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// diskUsage is the space a directory really occupies; torrent files are
// sparse, so apparent sizes would overstate it.
func diskUsage(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				n += st.Blocks * 512
			} else {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

func main() {
	cfg, err := LoadConfig()
	if err != nil {
		log.Fatal(err)
	}
	tr := findFFmpeg()
	if tr == nil {
		log.Printf("ffmpeg not found: the web app gets direct (untranscoded) links")
	}
	streamer, err := NewTorrentStreamer(cfg)
	if err != nil {
		log.Fatal(err)
	}
	a := newAddon(cfg, streamer, tr)
	go a.local.watch(context.Background())
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           a.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("listening on :%s, torrent port %d, cache %d GB in %s", cfg.Port, cfg.TorrentPort, cfg.CacheBytes>>30, cfg.DataDir)
	log.Printf("install URL: http://<this-host>:%s/%s/manifest.json", cfg.Port, cfg.Token)

	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
	streamer.Close()
}
