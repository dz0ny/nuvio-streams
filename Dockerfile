FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /nuvio-streams .

FROM alpine:3
# ffmpeg transcodes for the web app; mesa-va-gallium is the VAAPI driver for /dev/dri.
RUN apk add --no-cache ca-certificates ffmpeg mesa-va-gallium
# The NuvioTV web app served at / when WEB_PASSWORD is set.
ARG NUVIOTV_VERSION=1.6.5
ADD https://github.com/NuvioMedia/NuvioTVSmart/releases/download/${NUVIOTV_VERSION}/NuvioTV-Tizen-${NUVIOTV_VERSION}.wgt /tmp/app.wgt
RUN mkdir -p /web && cd /web && unzip -q /tmp/app.wgt && rm -rf /tmp/app.wgt services config.xml
COPY --from=build /nuvio-streams /usr/local/bin/nuvio-streams
ENV PORT=8787 DATA_DIR=/data WEB_DIR=/web
VOLUME /data
EXPOSE 8787 42069 42069/udp
CMD ["nuvio-streams"]
