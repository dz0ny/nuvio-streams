# nuvio-streams

[![docker](https://github.com/dz0ny/nuvio-streams/actions/workflows/docker.yml/badge.svg)](https://github.com/dz0ny/nuvio-streams/actions/workflows/docker.yml)
[![release](https://img.shields.io/github/v/release/dz0ny/nuvio-streams)](https://github.com/dz0ny/nuvio-streams/releases)
[![license](https://img.shields.io/github/license/dz0ny/nuvio-streams)](LICENSE)

An unofficial add-on for [Nuvio](https://github.com/NuvioMedia) and other
players that use the Stremio add-on protocol. It looks a title up on Torrentio,
downloads the torrent on your server and sends it to the player as an ordinary
HTTP video stream, so the TV or phone never joins the torrent network itself.

- Playback and seeking start without waiting for the whole file.
- The two best releases per resolution are listed, already downloaded ones first.
- [Jackett](https://github.com/Jackett/Jackett) can fill in when Torrentio has
  nothing usable.
- The NuvioTV web app is included. Video is transcoded for the browser, on the
  GPU (VAAPI) when there is one.
- A status page shows torrents and disk use, and can preload or delete them.
- The cache is capped; the oldest torrents are deleted first.

Only stream content you have the right to access.

## Install on Umbrel

This repo is an Umbrel community app store.

1. In the App Store, open the menu at the top right and choose
   **Community App Stores**.
2. Add `https://github.com/dz0ny/nuvio-streams`.
3. Install **Nuvio Streams**. It opens on port 8797, with the password Umbrel
   shows.

To use the Jackett app too, copy its API key into `JACKETT_API_KEY` in the
app's settings, under **Advanced → Environment variables**.

## Run with Docker

On Ubuntu or any Linux server, amd64 or arm64:

```bash
curl -fsSL https://get.docker.com | sudo sh    # if Docker is not installed
mkdir nuvio-streams && cd nuvio-streams
curl -fsSLO https://raw.githubusercontent.com/dz0ny/nuvio-streams/main/compose.yml
echo 'WEB_PASSWORD=your-password' > .env       # the default is "changeme"
sudo docker compose up -d
sudo docker compose logs | grep "install URL"
```

It runs in the background and starts again after a reboot. After editing
`compose.yml` or `.env`, run `sudo docker compose up -d` again; `restart` does
not pick up changes.

Update with:

```bash
sudo docker compose pull && sudo docker compose up -d
```

For GPU transcoding, uncomment the `/dev/dri` lines in `compose.yml`.

## Use

| Address | What it is |
|---|---|
| `http://<host>:8787/<token>/manifest.json` | the add-on; paste it into Nuvio |
| `http://<host>:8787/` | NuvioTV web app (password) |
| `http://<host>:8787/status` | torrents, cache and add-on links (password) |
| `http://<host>:8787/healthz` | answers `ok`, for uptime checks |

On Umbrel the port is 8797. The token is generated on first start, logged, and
kept in `DATA_DIR/token`. Anyone who has the add-on link can stream through
your server, so treat it like a password.

## Settings

All settings are environment variables.

| Variable | Default | |
|---|---|---|
| `WEB_PASSWORD` | empty (`changeme` in `compose.yml`) | password for the web app and status page; empty turns both off |
| `JACKETT_URL`, `JACKETT_API_KEY` | empty | Jackett as a second source; used only when both are set |
| `CACHE_GB` | `50` | disk space for torrents |
| `HLS_CACHE_GB` | `20` | disk space for transcoded video |
| `UPLOAD_KBPS` | `256` | upload limit to peers in KB/s; `0` is unlimited |
| `IDLE_MINUTES` | `10` | unload a torrent nobody has read for this long |
| `HW_ACCEL` | on | `off` transcodes on the CPU |
| `WEB_ADDONS` | empty | comma-separated manifest URLs the web app starts with |
| `ADDON_URLS` | the page's own address | comma-separated origins the status page lists the add-on at |
| `BASE_URL` | from the request | public address, if a proxy hides the real host |
| `TOKEN` | generated | pins the secret in the add-on link |
| `TORRENTIO_URL` | `https://torrentio.strem.fun` | Torrentio server |
| `TORRENTIO_OPTS` | `qualityfilter=threed,cam` | Torrentio options |
| `PORT` | `8787` | HTTP port |
| `TORRENT_PORT` | `42069` | peer port, TCP and UDP |
| `DATA_DIR` | `./data` (`/data` in the image) | torrents, transcoded video and the token |
| `WEB_DIR` | empty (`/web` in the image) | unpacked NuvioTV web app |

## Development

Needs Go 1.27, and FFmpeg for transcoding.

```bash
go test ./...
TOKEN=dev WEB_PASSWORD=dev go run .
```

GitHub Actions tests every push to `main` and publishes
`ghcr.io/dz0ny/nuvio-streams-addon:latest`. To release, push a version tag:

```bash
git tag -a v0.2.0 -m v0.2.0 && git push origin v0.2.0
```

That publishes the `0.2.0` and `0.2` images and a GitHub release. Then set the
new version and image digest in `nuvio-streams-addon/` so Umbrel offers the
update.

## License

[MIT](LICENSE)
