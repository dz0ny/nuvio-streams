# Nuvio torrent-stream add-on — design

## Intent
A Nuvio add-on, installed by URL, that answers stream requests with plain HTTP
links served by the Umbrel. Nuvio never touches BitTorrent; the Umbrel does.
Cinemeta keeps supplying catalog, search and metadata.

## Goals
- `stream` resource for `movie` and `series`, IMDb ids (`tt…`), no catalog.
- Results come from Torrentio; each is rewritten to
  `<base>/<token>/play/<infoHash>/<fileIdx>/<filename>`.
- That URL streams the file from the swarm with Range/206, HEAD and seeking.
- One container on the Umbrel, one port.
- Works unchanged on LAN, Tailscale and later a Cloudflare hostname.

## Non-goals
- Own catalog/search/metadata, debrid services, transcoding, subtitles, a UI.
- Cloudflare setup (later).

## Anti-goals
- An open torrent proxy: every route sits behind a secret token in the path.
- Filling the disk: cache is capped and idle torrents are dropped.

## Approaches
1. **Self-contained container (picked by user).** Add-on + streamer in one process.
2. Add-on + TorrServer. Mature streamer, but two containers and a custom app.
3. Return `infoHash` only and let the client torrent. Rejected: the point is
   that the client only speaks HTTP to the Umbrel.

## How (my calls)
- **Go, single static binary, `anacrolix/torrent`.** Its file reader already
  does seek-driven piece priority and readahead, so `http.ServeContent` gives
  correct Range handling. Not hand-rolled.
- **Base URL from the request** (`X-Forwarded-Proto`/`Host`), `BASE_URL` env
  overrides.
- **Token**: `TOKEN` env; generated and logged on first start if unset.
  Install URL is `<base>/<token>/manifest.json`.
- **Torrentio options** passed through `TORRENTIO_OPTS` env (providers,
  quality filter, sort). Default: sort by seeders, drop cam/screener.
- **Stream entries** keep Torrentio's name/title, add `behaviorHints.filename`,
  `bingeGroup`, `notWebReady: true`.
- **Lifecycle**: torrent added on first play request, metadata timeout 30 s,
  dropped after 10 min with no readers; data dir capped (default 50 GB),
  oldest torrents deleted first.
- **Torrentio responses cached** 30 min in memory.
- **Deploy without a registry**: cross-compile linux/amd64, upload the binary
  to the Umbrel's `/Home/nuvio-streams/`, run it from a stock `alpine` image
  via Dockge (Umbrel store app) with that folder bind-mounted. Direct port
  8787, not behind Umbrel's login proxy. Torrent port 42069 tcp/udp.

## Test
- Local run on the Mac: manifest, stream list, `curl` Range at start/middle/end
  of a public-domain torrent, HEAD.
- Install in the local Nuvio.app and play + seek.
- Repeat the curl checks against the Umbrel after deploy.

## Left to the builder
Package layout, logging, exact eviction bookkeeping.
