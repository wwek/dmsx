# syntax=docker/dockerfile:1

FROM node:26-bookworm-slim AS console
WORKDIR /src
COPY internal/server/ui/.gitkeep internal/server/ui/.gitkeep
COPY web/package.json web/package-lock.json web/
RUN cd web && npm ci --cache /tmp/npm-cache --no-audit --no-fund
COPY web/ web/
RUN cd web && npm run build

FROM golang:1.26-bookworm AS build
WORKDIR /src
ARG TARGETARCH=amd64
ARG GHOST_VERSION=v1.1.11
ARG VERSION=dev
ARG GOPROXY=https://goproxy.cn,https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
COPY --from=console /src/internal/server/ui internal/server/ui
COPY . .
RUN set -eux; \
    asset="gh-ost-linux-${TARGETARCH}.tar.gz"; \
    base="https://github.com/github/gh-ost/releases/download/${GHOST_VERSION}"; \
    curl -fsSL -o "${asset}" "${base}/${asset}"; \
    curl -fsSL -o SHA256SUMS "${base}/SHA256SUMS"; \
    grep " ${asset}\$" SHA256SUMS | sha256sum -c -; \
    tar -xzf "${asset}" gh-ost; \
    mv gh-ost internal/onlineddl/gh-ost; \
    rm -f "${asset}" SHA256SUMS
RUN go build -tags ghostembed -trimpath -buildvcs=false \
    -ldflags "-X dmsx/internal/version.Version=${VERSION}" \
    -o /out/dmsx ./cmd/dmsx

FROM debian:bookworm-slim AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        tzdata \
        default-mysql-client \
        postgresql-client \
        restic \
        libgssapi-krb5-2 \
        libgcc-s1 \
    && rm -rf /var/lib/apt/lists/*
COPY --from=mongo:8 /usr/bin/mongodump /usr/bin/mongorestore /usr/bin/mongosh /usr/local/bin/
COPY --from=build /out/dmsx /usr/local/bin/dmsx
COPY --from=build /src/internal/onlineddl/gh-ost /usr/local/bin/gh-ost
RUN groupadd --system dmsx \
    && useradd --system --gid dmsx --home-dir /var/lib/dmsx --shell /usr/sbin/nologin dmsx \
    && mkdir -p /var/lib/dmsx \
    && chown dmsx:dmsx /var/lib/dmsx
ENV DMSX_ADDR=0.0.0.0:8080 \
    DMSX_DATA=/var/lib/dmsx \
    HOME=/var/lib/dmsx
VOLUME ["/var/lib/dmsx"]
EXPOSE 8080
USER dmsx
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/usr/local/bin/dmsx", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/dmsx"]
CMD ["serve"]
