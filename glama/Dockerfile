# What Glama generates from build.json, for testing here (https://glama.ai/mcp/servers/peterisaaclabeb/wavelet).
# It builds the latest commit; Glama pins one. To run Wavelet, use ../Dockerfile. This one starts it empty, with no account, so Glama can list its MCP tools.
FROM debian:trixie-slim

ENV DEBIAN_FRONTEND=noninteractive \
    GLAMA_VERSION="1.0.0" \
    PYTHONUNBUFFERED=1

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl git && curl -fsSL https://deb.nodesource.com/setup_26.x | bash - && apt-get install -y --no-install-recommends nodejs && npm install -g mcp-proxy@6.9.0 pnpm@10.14.0 && node --version && curl -LsSf https://astral.sh/uv/install.sh | UV_INSTALL_DIR="/usr/local/bin" sh && uv python install 3.15 --default --preview && ln -s $(uv python find) /usr/local/bin/python && python --version && apt-get clean && rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*

WORKDIR /app

RUN git clone https://github.com/peterisaaclabeb/wavelet .

RUN case $(dpkg --print-architecture) in amd64) a=amd64 s=174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91;; arm64) a=arm64 s=6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb;; esac; curl -fsSL -o /tmp/go.tgz https://go.dev/dl/go1.27.5.linux-$a.tar.gz && echo "$s  /tmp/go.tgz" | sha256sum -c - && tar -C /usr/local -xzf /tmp/go.tgz && rm /tmp/go.tgz

RUN CGO_ENABLED=0 /usr/local/go/bin/go build -trimpath -ldflags '-s -w -X main.version=glama' -o /usr/local/bin/wavelet . && rm -rf /usr/local/go /root/go /root/.cache/go-build

RUN mkdir -p /data/media

ENV PATH="/app/node_modules/.bin:$PATH"

CMD ["mcp-proxy", "--", "sh", "-c", "MEDIA_DIR=/data/media LISTEN=127.0.0.1:8780 DATABASE_URL= exec wavelet mcp 2>/data/wavelet.log"]
