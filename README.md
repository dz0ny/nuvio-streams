# nuvio-streams

[![docker](https://github.com/dz0ny/nuvio-streams/actions/workflows/docker.yml/badge.svg)](https://github.com/dz0ny/nuvio-streams/actions/workflows/docker.yml)
[![release](https://img.shields.io/github/v/release/dz0ny/nuvio-streams)](https://github.com/dz0ny/nuvio-streams/releases)

Stremio-protocol stream add-on for Nuvio. Looks titles up on Torrentio and
serves the chosen torrent file as a plain HTTP stream from this server.

Install URL: `http://<host>:8787/<token>/manifest.json` (token is logged at
start and stored in `DATA_DIR/token`).

Env: `PORT` `TOKEN` `DATA_DIR` `BASE_URL` `TORRENTIO_URL` `TORRENTIO_OPTS`
`CACHE_GB` `IDLE_MINUTES` `TORRENT_PORT` — defaults in `config.go`.

`JACKETT_URL` + `JACKETT_API_KEY` add Jackett as a second source; leave them
empty to run on Torrentio alone.

## Run with Docker (Ubuntu)

GitHub Actions builds `ghcr.io/dz0ny/nuvio-streams-addon` (amd64, arm64) on every
push to `main` (`latest`) and every version tag (`0.1.0`, `0.1`).

```bash
curl -fsSL https://get.docker.com | sudo sh    # if Docker is not installed
mkdir nuvio-streams && cd nuvio-streams
curl -fsSLO https://raw.githubusercontent.com/dz0ny/nuvio-streams/main/compose.yml
sudo docker compose up -d
sudo docker compose logs | grep "install URL"
```

It keeps running in the background and starts again after a reboot. Update
with `sudo docker compose pull && sudo docker compose up -d`. Settings are in
`compose.yml`.

Status page: `http://<host>:8787/status`, web app: `http://<host>:8787/`. The
password is `changeme`; set your own before the port is reachable from outside:

```bash
echo 'WEB_PASSWORD=your-password' > .env && sudo docker compose up -d
```

## Install on Umbrel

This repo is also an Umbrel community app store. In the App Store, open the
menu at the top right, choose Community App Stores, add
`https://github.com/dz0ny/nuvio-streams` and install Nuvio Streams. It opens on
port 8797 with the password Umbrel shows; Jackett is optional and is turned on
in the app's settings.

## Build

`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o dist/nuvio-streams .`
`deploy/compose.yml` is a Dockhand stack that builds from that binary.

## License

[MIT](LICENSE)
