# Built on the machine's own platform and cross-compiled, so multi-arch images (amd64, arm64) build quickly.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /wavelet .

FROM debian:bookworm-slim
LABEL org.opencontainers.image.source=https://github.com/peterisaaclabeb/wavelet \
      org.opencontainers.image.description="Wavelet: your WhatsApp and Telegram, self-hosted" \
      org.opencontainers.image.licenses=MIT \
      io.modelcontextprotocol.server.name=io.github.peterisaaclabeb/wavelet
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata && rm -rf /var/lib/apt/lists/*
COPY --from=build /wavelet /usr/local/bin/wavelet
ENV MEDIA_DIR=/data/media LISTEN=:8780
EXPOSE 8780
ENTRYPOINT ["wavelet"]
