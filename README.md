<p align="center">
  <img src="./docs/icon.svg" alt="Nuvio Streams icon" width="120" />
</p>

<h1 align="center">Nuvio Streams</h1>

<p align="center">
  Your server does the torrenting. Your TV just plays a video.
</p>

<p align="center">
  <a href="https://github.com/dz0ny/nuvio-streams/actions/workflows/docker.yml"><img alt="Build" src="https://github.com/dz0ny/nuvio-streams/actions/workflows/docker.yml/badge.svg" /></a>
  <a href="https://github.com/dz0ny/nuvio-streams/releases"><img alt="Release" src="https://img.shields.io/github/v/release/dz0ny/nuvio-streams" /></a>
  <img alt="Image" src="https://img.shields.io/badge/image-amd64%20%7C%20arm64-2496ED?logo=docker&logoColor=white" />
  <img alt="Umbrel" src="https://img.shields.io/badge/umbrelOS-community%20app-5351FB?logo=umbrel&logoColor=white" />
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/github/license/dz0ny/nuvio-streams" /></a>
</p>

Nuvio Streams is an unofficial add-on for [Nuvio](https://github.com/NuvioMedia)
and other players that use the Stremio add-on protocol. It looks a title up on
Torrentio, downloads the torrent on your own server, and sends it to the player
as an ordinary HTTP video stream. The TV or phone never joins the torrent
network itself.

It runs as one container on an Umbrel or any Linux server.

## Screenshots

<p align="center">
  <img src="./docs/screenshots/status.png" alt="Status page listing cached torrents, disk use and add-on links" width="900" />
</p>

## Highlights

- Playback and seeking start without waiting for the whole file
- A short list to pick from: the two best releases each in 4K, 1080p and 720p
- Releases you already downloaded are listed first
- [Jackett](https://github.com/Jackett/Jackett) can fill in when Torrentio has nothing usable
- NuvioTV web app included, so you can watch in a browser too
- Video is transcoded for the browser, on the GPU (VAAPI) when there is one
- Learns what each device can't play and converts it to H.264 for that device
- Capped cache that deletes the oldest torrents first
- Upload limit, so seeding doesn't fill your home connection

## Feature Overview

| Area | What you get |
|---|---|
| Add-on | One link that works in Nuvio on every device |
| Sources | Torrentio, with Jackett as an optional second source |
| Streaming | Plain HTTP with seeking, straight from the torrent as it downloads |
| Web app | NuvioTV in the browser, behind a password |
| Transcoding | H.264/AAC for browsers, on the GPU or the CPU |
| Status page | Torrents, disk use, what was watched on which device, and add-on links, with preload and delete |
| Storage | Separate size limits for torrents and transcoded video |
| Access | A secret in the add-on link, and a password on the pages |

## How It Works

1. You open a title, and the player asks the add-on for streams.
2. The add-on looks it up on Torrentio, or on Jackett when Torrentio has nothing usable.
3. You pick a release. The server starts downloading the part you are watching.
4. The player gets it as a normal video file, and can seek anywhere in it.
5. The file stays in the cache, so the next play starts from disk.

### When a device can't play a format

Players don't tell the server what they can decode, so it learns from what
happens. When a device drops two releases in the same format soon after
starting them, each for another release of the same title, the server converts
that format to H.264 (up to 1080p, HDR turned into normal colours) for that
device from then on. A format that played for three minutes counts as working.
After 30 days the original is tried again.

The status page lists each device with what was learned, and lets you choose
**Auto**, **Original**, **No H.265** or **Always convert** for it. Choosing
Auto also starts the learning over. Devices are told apart by their address on
the home network and the app they use.

Away from home your upload speed is the limit, so devices there get every
video as H.264 with stereo AAC sound, whatever the release is. The player
moves between 1080p (about 6 Mbit/s), 720p (3) and 480p (1.5) as the connection
allows; players built on FFmpeg or mpv (Nuvio on iPhone and Apple TV) can't, and get
1080p. Under **Quality away from home** on the status page you can limit an app
to 720p or 480p. Choose **Original** for a device to turn
that off. Without `LOCAL_URL`, everything that comes through Cloudflare counts
as away.

Only stream content you have the right to access.

## Install

### Umbrel

This repo is an Umbrel community app store.

1. In the App Store, open the menu at the top right and choose **Community App Stores**.
2. Add `https://github.com/dz0ny/nuvio-streams`.
3. Install **Nuvio Streams**. It opens on port 8797, with the password Umbrel shows.

To use the Jackett app too, copy its API key into `JACKETT_API_KEY` in the
app's settings, under **Advanced → Environment variables**.

### Docker

On Ubuntu or any Linux server. If Docker is not installed yet:

```bash
curl -fsSL https://get.docker.com | sudo sh
```

Then pick a password and start it:

```bash
mkdir nuvio-streams && cd nuvio-streams
curl -fsSLO https://raw.githubusercontent.com/dz0ny/nuvio-streams/main/compose.yml
echo 'WEB_PASSWORD=your-password' > .env
sudo docker compose up -d
```

It runs in the background and starts again after a reboot. Without a `.env`
file the password is `changeme`. For GPU transcoding, uncomment the `/dev/dri`
lines in `compose.yml`.

To update:

```bash
sudo docker compose pull && sudo docker compose up -d
```

## First Run

1. Open `http://<host>:8787/status` and log in. On Umbrel the port is 8797.
2. Copy the add-on link.
3. Add the link in Nuvio, under add-ons.
4. Open a title and pick a stream.

| Address | What it is |
|---|---|
| `/` | NuvioTV web app (password) |
| `/status` | torrents, cache and add-on links (password) |
| `/<token>/manifest.json` | the add-on link |
| `/healthz` | answers `ok`, for uptime checks |

The token is generated on first start and kept in `DATA_DIR/token`. Anyone who
has the add-on link can stream through your server, so treat it like a
password.

## Settings

All settings are environment variables. After editing `compose.yml` or `.env`,
run `sudo docker compose up -d` again; `restart` does not pick up changes.

| Variable | Default | What it does |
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
| `LOCAL_URL` | empty | address on your home network, such as `http://192.168.1.10:8787`. Devices at home that use the Cloudflare address play from here, and go back to Cloudflare when they can't reach it. The log has a `play` line with the route each play took, and the IP address and app it came from |
| `HOME_NETWORKS` | empty | extra public networks that count as home, such as your IPv6 `/64`. The server finds its own IPv4 address, and IPv6 when its container has it |
| `BASE_URL` | from the request | public address, if a proxy hides the real host |
| `TOKEN` | generated | pins the secret in the add-on link |
| `CINEMETA_URL` | `https://v3-cinemeta.strem.io` | where titles are looked up for Jackett searches |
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
