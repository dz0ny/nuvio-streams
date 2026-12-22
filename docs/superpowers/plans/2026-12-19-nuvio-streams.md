# Nuvio Streams Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A single Go binary that serves a Stremio-protocol stream add-on for Nuvio, wrapping Torrentio and streaming the chosen torrent file over HTTP from the Umbrel.

**Architecture:** One `net/http` server. `/​<token>/stream/...` fetches Torrentio and rewrites each `infoHash` result into a `/​<token>/play/...` URL on the same host. `/play` adds the torrent to an `anacrolix/torrent` client and serves the file through `http.ServeContent` on the library's seeking reader.

**Tech Stack:** Go 1.27, `github.com/anacrolix/torrent`, stdlib only otherwise. Deploy: `alpine` container run by Dockge on umbrelOS (amd64).

**Spec:** `docs/design.md`

## Global Constraints

- Module `nuvio-streams`, all code in package `main` at repo root.
- Every route except `/healthz` is under `/<token>/`; wrong token → 404.
- Env: `PORT` (8787), `TOKEN` (generated + logged if empty, persisted to `DATA_DIR/token`), `DATA_DIR` (`./data`), `BASE_URL` (empty = derive from request), `TORRENTIO_URL` (`https://torrentio.strem.fun`), `TORRENTIO_OPTS` (`sort=seeders|qualityfilter=scr,cam`), `CACHE_GB` (50), `IDLE_MINUTES` (10), `TORRENT_PORT` (42069).
- Stream types `movie`, `series`; id prefix `tt`; no catalogs.
- Metadata timeout 30 s → 504.
- No registry push. Binary is cross-compiled `GOOS=linux GOARCH=amd64 CGO_ENABLED=0`.

## Review Focus

1. Torrentio down / non-200 / bad JSON → `{"streams":[]}` with 200, never a 5xx (Nuvio shows other add-ons' results).
2. `fileIdx` missing or out of range → pick the largest file in the torrent.
3. Filename with spaces, `#`, `?`, unicode in the play URL → path-escaped, and the handler ignores it (identity is hash + index).
4. Malformed `infoHash` (not 40 hex) → 400, no torrent added.
5. Request behind a proxy (`X-Forwarded-Proto: https`, `X-Forwarded-Host`) → generated URLs use them.

---

### Task 1: Config, token gate, manifest

**Files:** Create `go.mod`, `main.go`, `config.go`, `addon.go`, `addon_test.go`

**Interfaces — Produces:**
- `type Config struct{ Port, Token, DataDir, BaseURL, TorrentioURL, TorrentioOpts string; CacheBytes int64; Idle time.Duration; TorrentPort int }`
- `func LoadConfig() (Config, error)`
- `type Streamer interface{ ServePlay(w http.ResponseWriter, r *http.Request, hash string, idx int) }`
- `func NewServer(cfg Config, s Streamer) http.Handler`
- `func baseURL(cfg Config, r *http.Request) string`

- [ ] Test `TestManifest`: `GET /tok/manifest.json` → 200, JSON has `id=="dev.local.nuvio-streams"`, `resources==["stream"]`, `types==["movie","series"]`, `idPrefixes==["tt"]`, `catalogs==[]`, header `Access-Control-Allow-Origin: *`.
- [ ] Test `TestTokenGate`: `GET /bad/manifest.json` → 404; `GET /healthz` → 200.
- [ ] Test `TestBaseURL`: no headers → `http://<Host>`; with `X-Forwarded-Proto: https` + `X-Forwarded-Host: a.example` → `https://a.example`; `cfg.BaseURL` set → that value, trailing slash trimmed.
- [ ] Run, see fail; implement; run, pass. `main.go` wires `LoadConfig` → `NewServer` → `ListenAndServe`.

### Task 2: Torrentio rewrite

**Files:** Create `torrentio.go`, `torrentio_test.go`; modify `addon.go`

**Interfaces — Produces:** `func (a *addon) streams(ctx context.Context, r *http.Request, typ, id string) []Stream`; route `GET /<token>/stream/{type}/{id}.json`.

- [ ] Test `TestRewrite` (httptest upstream returning two Torrentio entries, one with `fileIdx` 1 + `behaviorHints.filename` `"A B#1.mkv"`, one without `fileIdx`/filename): output entry 1 `url == base+"/tok/play/<hash>/1/A%20B%231.mkv"`, no `infoHash`/`fileIdx` keys, `name`/`title` preserved, `behaviorHints.notWebReady==true`, `filename` and `bingeGroup` preserved; entry 2 url ends `/play/<hash>/-1/video`.
- [ ] Test `TestUpstreamPath`: upstream receives `/sort=seeders|qualityfilter=scr,cam/stream/series/tt1:1:2.json`.
- [ ] Test `TestUpstreamFailure`: upstream 500, and invalid JSON → 200 `{"streams":[]}`.
- [ ] Test `TestCache`: two requests within TTL (30 min) hit upstream once; failures are not cached.
- [ ] Implement with a browser-like `User-Agent`, 15 s timeout.

### Task 3: Torrent streamer

**Files:** Create `streamer.go`, `streamer_test.go`; modify `main.go`

**Interfaces — Produces:** `func NewTorrentStreamer(cfg Config) (*TorrentStreamer, error)`, implements `Streamer`; `func pickFile(lengths []int64, idx int) int`; `func (s *TorrentStreamer) Close()`.

- [ ] Test `TestPickFile`: `([10,99,5], 1)→1`; `([10,99,5], -1)→1`; `([10,99,5], 7)→1`.
- [ ] Test `TestPlayBadHash`: `GET /tok/play/xyz/0/a.mkv` → 400.
- [ ] Test `TestPlayRanges` (two in-process anacrolix clients, seeder with a generated 4 MiB file, DHT/trackers off, leecher has seeder added as peer): via `NewServer`, `HEAD` → 200 with `Content-Length` 4194304 and `Accept-Ranges: bytes`; `Range: bytes=0-99`, `bytes=2000000-2000099`, `bytes=-100` → 206 with bytes equal to the source.
- [ ] Implement: `AddMagnet("magnet:?xt=urn:btih:"+hash + default public trackers)`, wait `GotInfo` ≤30 s else 504, `f.NewReader()` with `SetResponsive()` and 32 MiB readahead, `http.ServeContent`. Track reader count and last-use per hash.
- [ ] Implement janitor (every minute): drop torrents idle > `cfg.Idle` with zero readers; then while `DATA_DIR/torrents` size > `CacheBytes`, delete the least-recently-used non-active torrent's data. Test `TestEvictOrder` on the pure selection function `evict(entries []entry, limit int64) []string`.

### Task 4: Live check and Nuvio install

- [ ] `go build`, run on Mac with `TOKEN=dev`. `curl` manifest; `curl /dev/stream/movie/tt0032138.json` → ≥1 stream with `url`.
- [ ] Range check against a public-domain torrent (Big Buck Bunny, `dd8255ecdc7ca55fb0bbf81323d87062db1f6d1c`): HEAD, start/middle/end 206.
- [ ] Add `http://<mac-lan-ip>:8787/dev/manifest.json` in local Nuvio.app; play and seek a title.

### Task 5: Deploy to Umbrel

**Files:** Create `deploy/compose.yml`, `README.md`

- [ ] Cross-compile; install Dockge; upload binary to `/Home/nuvio-streams/nuvio-streams`.
- [ ] Compose: `image: alpine:3`, `network_mode: host`, volume `<umbrel home>/nuvio-streams:/app`, `command: /app/nuvio-streams`, env `DATA_DIR=/app/data`, `restart: unless-stopped`.
- [ ] Repeat Task 4 curl checks against `http://<umbrel>:8787`; give the user the install URL.
