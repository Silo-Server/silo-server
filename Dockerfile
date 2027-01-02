# Node.js for the runtime Jellyfin Web installer, which builds upstream
# jellyfin-web in the container. Jellyfin Web 12.x requires Node.js >=24,
# independent of the Silo frontend toolchain. The installer runs the npm
# release each Jellyfin Web version declares in engines.npm.
FROM node:24-slim AS jellyfin_web_node

# Stage 1: Build frontend
FROM node:24-slim AS frontend
RUN corepack enable && corepack prepare pnpm@10.34.10 --activate
WORKDIR /app/web
COPY web/package.json web/pnpm-lock.yaml ./
COPY web/patches/ ./patches/
COPY web/vendor/foliate-js ./vendor/foliate-js
RUN --mount=type=cache,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile
COPY web/ .
# The v2 contract fixtures are imported by web tests, which `tsrs -b` type-checks
# as part of the build; they live outside web/ so copy them explicitly.
COPY contracts/api/v2/fixtures/ /app/contracts/api/v2/fixtures/
# Web tests also import the shared design schema vectors under docs/.
COPY docs/design/schemas/ /app/docs/design/schemas/
RUN pnpm run build

# Allow a build to inject prebuilt frontend assets via a named `frontend_dist`
# context instead of running the frontend stage.
FROM scratch AS frontend_dist
COPY --from=frontend /app/web/dist/. /

# Match the runtime distribution and keep the native build cached across Go changes.
FROM golang:1.27-trixie AS libvips
RUN --mount=type=bind,source=scripts/build-libvips.sh,target=/tmp/build-libvips.sh sh /tmp/build-libvips.sh

FROM libvips AS build
ENV CGO_ENABLED=1
ENV GOPROXY=https://proxy.golang.org,direct
ENV GOPRIVATE=github.com/Silo-Server/*
ENV GONOSUMDB=github.com/Silo-Server/*
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY internal/ internal/
COPY migrations/ migrations/
# The settings contract is a Go package (contracts/settings/v1) that embeds the
# manifest, so the binary carries the exact bytes it was built from. It lives
# outside internal/ because clients vendor these files.
COPY contracts/ contracts/
RUN --network=none go build -trimpath ./internal/... ./migrations/... ./contracts/...
COPY cmd/ cmd/
COPY web/embed.go web/embed.go
COPY --from=frontend_dist / web/dist
# Link once, with the metadata for this image.
ARG BUILD_REVISION
ARG BUILD_DIRTY=false
ARG BUILD_NUMBER
ARG BUILD_DATE
RUN --network=none go build -trimpath \
    -ldflags "-s -w -X github.com/Silo-Server/silo-server/internal/buildinfo.revisionOverride=${BUILD_REVISION} -X github.com/Silo-Server/silo-server/internal/buildinfo.dirtyOverride=${BUILD_DIRTY} -X github.com/Silo-Server/silo-server/internal/buildinfo.buildNumberOverride=${BUILD_NUMBER} -X github.com/Silo-Server/silo-server/internal/buildinfo.builtAtOverride=${BUILD_DATE}" \
    -o /silo ./cmd/silo/

# Allow CI to inject a binary built with a persistent Go cache via a named
# `silo_dist` context while local builds compile it in Docker.
FROM scratch AS silo_dist
COPY --from=build /silo /silo

# The macOS transcode node (darwin/arm64), cross-compiled on the build host.
# The silo_node tag leaves out libvips and the web app, so it needs no cgo and
# links only system frameworks; the Go linker signs it ad hoc. A Mac copies it
# out of the image so it matches this server (docs/architecture/transcode-nodes.md).
FROM --platform=$BUILDPLATFORM golang:1.27 AS node_darwin
ENV GOPROXY=https://proxy.golang.org,direct
ENV GOPRIVATE=github.com/Silo-Server/*
ENV GONOSUMDB=github.com/Silo-Server/*
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY internal/ internal/
COPY migrations/ migrations/
COPY contracts/ contracts/
COPY cmd/ cmd/
COPY web/embed.go web/embed_node.go web/
RUN --network=none CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -tags silo_node -trimpath -o /dev/null ./cmd/silo/
ARG BUILD_REVISION
ARG BUILD_DIRTY=false
ARG BUILD_NUMBER
ARG BUILD_DATE
RUN --network=none CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -tags silo_node -trimpath \
    -ldflags "-s -w -X github.com/Silo-Server/silo-server/internal/buildinfo.revisionOverride=${BUILD_REVISION} -X github.com/Silo-Server/silo-server/internal/buildinfo.dirtyOverride=${BUILD_DIRTY} -X github.com/Silo-Server/silo-server/internal/buildinfo.buildNumberOverride=${BUILD_NUMBER} -X github.com/Silo-Server/silo-server/internal/buildinfo.builtAtOverride=${BUILD_DATE}" \
    -o /silo-darwin-arm64 ./cmd/silo/

# Allow CI to inject a Developer ID signed and notarized macOS node binary
# via a named `node_darwin_dist` context while local builds keep compiling
# the ad-hoc signed binary in Docker.
FROM scratch AS node_darwin_dist
COPY --from=node_darwin /silo-darwin-arm64 /silo-darwin-arm64

# Everything the runtime needs that a commit rarely changes. The stages after it
# add only this commit's files, so a build reuses these layers and an update
# downloads only what changed. CI passes the date as DEPS_DATE, which rebuilds
# them on the first build of each day: the upgrade picks up Debian security
# updates, including for packages already in the base image between Debian's
# refreshes of the trixie-slim tag. Update the pinned Intel packages and libvips
# separately.
FROM debian:trixie-slim AS runtime_deps
ARG TARGETARCH
# Debian trixie's Intel media driver cannot encode H.264, HEVC or AV1 on Panther
# Lake. These newer Debian builds install on trixie. The build fetches them from
# deb.debian.org while Debian still carries them, then from snapshot.debian.org,
# which keeps them after Debian moves on. Debian updates do not reach pinned
# packages, so bump these by hand.
ARG DEBIAN_SNAPSHOT=20261021T083704Z
ARG INTEL_LIBVA_VERSION=2.24.1-2
ARG INTEL_GMMLIB_VERSION=22.10.2+ds1-1
ARG INTEL_MEDIA_DRIVER_VERSION=26.3.5+ds1-1
ARG INTEL_VPL_GPU_VERSION=26.3.3-1
ARG INTEL_IGC_VERSION=2.43.9
ARG INTEL_IGC_BUILD=23453
ARG INTEL_NEO_VERSION=26.44.40734.8
# Intel's current OpenCL runtime only drives Gen12 and newer graphics. Gen8 to
# Gen11 (UHD 630, Jasper Lake and similar) need the legacy1 runtime and its
# IGC 1.x compiler, which install alongside the current ones.
ARG INTEL_IGC_LEGACY_VERSION=1.0.17537.24
ARG INTEL_NEO_LEGACY_VERSION=24.35.30872.36
# internal/playback/subtitle_plain_webvtt.go writes the bytes this FFmpeg does.
# Before a bump, run TestPlainSubRipConvertsWithoutFFmpeg with the new ffmpeg on PATH.
ARG SILO_FFMPEG_VERSION=8.1.3-silo9
ARG SILO_FFMPEG_SHA256_AMD64=6590aa95cbd860920f7003fb738e6f6783bad16a0090eae2c8bc5892d70aff99
ARG SILO_FFMPEG_SHA256_ARM64=ecf7831ef1146e8ad209ec42390be77ad9207c20cf37ebd6dc880ff15ad1587e
# SHA-256 of the PGDG signing key file (primary key B97B0AFCAA1A47F044F244A07FCC7D46ACCC4CF8).
# The key comes from the same host as the packages, so pin it here.
ARG PGDG_KEY_SHA256=0144068502a1eddd2a0280ede10ef607d1ec592ce819940991203941564e8e76
ARG DEPS_DATE=
# Backups run pg_dump and pg_restore on the API server (internal/backup), and
# pg_dump must be at least the database server's major version, so the
# PostgreSQL 18 client comes from the PostgreSQL apt repository, as the
# omnibus image's server does.
RUN echo "Packages as of ${DEPS_DATE:-this build}" && \
    apt-get update && \
    apt-get upgrade -y && \
    apt-get install -y --no-install-recommends ca-certificates curl && \
    install -d /etc/apt/keyrings && \
    curl -fsSL --retry 5 --retry-all-errors -o /etc/apt/keyrings/pgdg.asc https://apt.postgresql.org/pub/repos/apt/ACCC4CF8.asc && \
    echo "${PGDG_KEY_SHA256}  /etc/apt/keyrings/pgdg.asc" | sha256sum -c - && \
    echo "deb [signed-by=/etc/apt/keyrings/pgdg.asc arch=${TARGETARCH}] https://apt.postgresql.org/pub/repos/apt trixie-pgdg main" \
      > /etc/apt/sources.list.d/pgdg.list && \
    apt-get update && \
    apt-get install -y --no-install-recommends \
      git fonts-noto-core fonts-noto-cjk postgresql-client-18 \
      libcgif0 libexif12 libexpat1 libglib2.0-0t64 libheif1 libhwy1t64 \
      libimagequant0 libjpeg62-turbo liblcms2-2 libpng16-16t64 librsvg2-2 libtiff6 libwebpdemux2 \
      libass9 libbluray2 libchromaprint1 libdav1d7 libdrm2 \
      libfontconfig1 libfreetype6 libfribidi0 libgmp10 \
      libgnutls30t64 libharfbuzz0b libmp3lame0 libopenmpt0t64 \
      libopus0 libshaderc1 libsvtav1enc2 libtheora0 libva2 libva-drm2 \
      libvorbis0a libvorbisenc2 libvpx9 libvulkan1 libwebp7 libwebpmux3 \
      libx264-164 libx265-215 libxml2 libzimg2 libzvbi0t64 \
      ocl-icd-libopencl1 mesa-va-drivers mesa-vulkan-drivers \
      tesseract-ocr tesseract-ocr-eng && \
    if [ "${TARGETARCH}" = "amd64" ]; then \
      apt-get install -y --no-install-recommends libvpl2; \
    fi && \
    case "${TARGETARCH}" in \
      amd64) SILO_FFMPEG_SHA256="${SILO_FFMPEG_SHA256_AMD64}" ;; \
      arm64) SILO_FFMPEG_SHA256="${SILO_FFMPEG_SHA256_ARM64}" ;; \
      *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac && \
    curl -fsSL --retry 5 --retry-all-errors \
      -o /tmp/silo-ffmpeg.tar.gz \
      "https://github.com/Silo-Server/silo-ffmpeg/releases/download/v${SILO_FFMPEG_VERSION}/silo-ffmpeg-${SILO_FFMPEG_VERSION}-linux-${TARGETARCH}.tar.gz" && \
    echo "${SILO_FFMPEG_SHA256}  /tmp/silo-ffmpeg.tar.gz" | sha256sum -c - && \
    tar -C /opt -xzf /tmp/silo-ffmpeg.tar.gz && \
    rm -f /tmp/silo-ffmpeg.tar.gz && \
    if [ -d /opt/silo-ffmpeg/lib ]; then \
      echo "/opt/silo-ffmpeg/lib" > /etc/ld.so.conf.d/silo-ffmpeg.conf && \
      ldconfig; \
    fi && \
    ln -sf /opt/silo-ffmpeg/bin/ffmpeg /usr/local/bin/ffmpeg && \
    ln -sf /opt/silo-ffmpeg/bin/ffprobe /usr/local/bin/ffprobe && \
    ! ldd /opt/silo-ffmpeg/bin/ffmpeg | grep -q "not found" && \
    ! ldd /opt/silo-ffmpeg/bin/ffprobe | grep -q "not found" && \
    rm -rf /var/lib/apt/lists/*
# The non-free iHD driver provides full VAAPI/QSV HuC support. It needs the
# matching libva and gmmlib, and QSV AV1 on Panther Lake needs the newer
# libmfx-gen. Supply the matching manifest when overriding any version above.
ARG INTEL_MEDIA_CHECKSUMS=scripts/intel-media.sha256
COPY ${INTEL_MEDIA_CHECKSUMS} /tmp/intel-media.sha256
RUN if [ "${TARGETARCH}" = "amd64" ]; then \
      media_dir="$(mktemp -d)" && \
      cd "${media_dir}" && \
      fetch_deb() { \
        curl -fsSLO --retry 3 --connect-timeout 20 --speed-limit 1024 --speed-time 60 "https://deb.debian.org/debian/pool/$1" || \
        curl -fsSLO --retry 8 --retry-all-errors --retry-max-time 600 --connect-timeout 20 --speed-limit 1024 --speed-time 60 "https://snapshot.debian.org/archive/debian/${DEBIAN_SNAPSHOT}/pool/$1"; \
      } && \
      fetch_deb "main/libv/libva/libva2_${INTEL_LIBVA_VERSION}_amd64.deb" && \
      fetch_deb "main/libv/libva/libva-drm2_${INTEL_LIBVA_VERSION}_amd64.deb" && \
      fetch_deb "main/i/intel-gmmlib/libigdgmm12_${INTEL_GMMLIB_VERSION}_amd64.deb" && \
      fetch_deb "main/o/onevpl-intel-gpu/libmfx-gen1.2_${INTEL_VPL_GPU_VERSION}_amd64.deb" && \
      fetch_deb "non-free/i/intel-media-driver-non-free/intel-media-va-driver-non-free_${INTEL_MEDIA_DRIVER_VERSION}_amd64.deb" && \
      sha256sum -- *.deb > downloaded.sha256 && \
      LC_ALL=C sort /tmp/intel-media.sha256 > expected.sha256 && \
      LC_ALL=C sort downloaded.sha256 | diff -u expected.sha256 - && \
      apt-get update && \
      apt-get install -y --no-install-recommends ./*.deb && \
      cd / && \
      rm -rf "${media_dir}" /var/lib/apt/lists/*; \
    fi
# Explicit modern-runtime image option for isolated Intel Flex/DG2 devices.
# The default preserves Media SDK for older supported Intel graphics.
ARG INTEL_QSV_RUNTIME=auto
COPY scripts/configure-intel-qsv-runtime.sh /tmp/configure-intel-qsv-runtime.sh
RUN sh /tmp/configure-intel-qsv-runtime.sh "${INTEL_QSV_RUNTIME}" "${TARGETARCH}" && \
    rm /tmp/configure-intel-qsv-runtime.sh
# Debian's Intel OpenCL runtime lags newer Intel media hardware. Install the
# current NEO + legacy1 runtimes on amd64 so QSV/VAAPI OpenCL tone mapping
# works across Gen8-Gen11 and Gen12+/Arc/Flex/Arrow Lake. Other architectures
# retain software tone mapping unless their own hardware executor probes clean.
# Supply the matching manifest when overriding any OpenCL or compiler version above.
# Intel's compiler packages install to /usr/local/lib without running ldconfig,
# and the OpenCL runtime aborts when it cannot find them.
ARG INTEL_OPENCL_CHECKSUMS=scripts/intel-opencl.sha256
COPY ${INTEL_OPENCL_CHECKSUMS} /tmp/intel-opencl.sha256
RUN if [ "${TARGETARCH}" = "amd64" ]; then \
      runtime_dir="$(mktemp -d)" && \
      cd "${runtime_dir}" && \
      curl -fsSLO --retry 5 --retry-all-errors "https://github.com/intel/intel-graphics-compiler/releases/download/v${INTEL_IGC_VERSION}/intel-igc-core-2_${INTEL_IGC_VERSION}+${INTEL_IGC_BUILD}_amd64.deb" && \
      curl -fsSLO --retry 5 --retry-all-errors "https://github.com/intel/intel-graphics-compiler/releases/download/v${INTEL_IGC_VERSION}/intel-igc-opencl-2_${INTEL_IGC_VERSION}+${INTEL_IGC_BUILD}_amd64.deb" && \
      curl -fsSLO --retry 5 --retry-all-errors "https://github.com/intel/compute-runtime/releases/download/${INTEL_NEO_VERSION}/intel-opencl-icd_${INTEL_NEO_VERSION}-0_amd64.deb" && \
      curl -fsSLO --retry 5 --retry-all-errors "https://github.com/intel/intel-graphics-compiler/releases/download/igc-${INTEL_IGC_LEGACY_VERSION}/intel-igc-core_${INTEL_IGC_LEGACY_VERSION}_amd64.deb" && \
      curl -fsSLO --retry 5 --retry-all-errors "https://github.com/intel/intel-graphics-compiler/releases/download/igc-${INTEL_IGC_LEGACY_VERSION}/intel-igc-opencl_${INTEL_IGC_LEGACY_VERSION}_amd64.deb" && \
      curl -fsSLO --retry 5 --retry-all-errors "https://github.com/intel/compute-runtime/releases/download/${INTEL_NEO_LEGACY_VERSION}/intel-opencl-icd-legacy1_${INTEL_NEO_LEGACY_VERSION}_amd64.deb" && \
      sha256sum -- *.deb > downloaded.sha256 && \
      LC_ALL=C sort /tmp/intel-opencl.sha256 > expected.sha256 && \
      LC_ALL=C sort downloaded.sha256 | diff -u expected.sha256 - && \
      apt-get update && \
      apt-get install -y --no-install-recommends ./*.deb && \
      ldconfig && \
      cd / && \
      rm -rf "${runtime_dir}" /var/lib/apt/lists/*; \
    fi
# Let oneVPL find the legacy Intel runtime shipped with silo-ffmpeg.
ENV ONEVPL_SEARCH_PATH=/opt/silo-ffmpeg/lib
RUN mkdir -p /tmp/silo-transcode /var/lib/silo/artwork /var/lib/silo/compat/jellyfin-web
COPY --from=jellyfin_web_node /usr/local/bin/node /usr/local/bin/node
COPY --from=jellyfin_web_node /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
RUN ln -sf ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm && \
    ln -sf ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
# Node.js verifies TLS against its own bundled CA list, which Debian's
# ca-certificates updates do not reach. Use the system store instead, so a CA
# that Debian removes stops being trusted by npm as well.
ENV NODE_OPTIONS=--use-openssl-ca
LABEL io.silo.intel-qsv-runtime="${INTEL_QSV_RUNTIME}"
COPY --from=libvips /usr/local/lib/libvips.so.42.* /usr/local/lib/
COPY --from=libvips /usr/local/share/doc/libvips/ /usr/local/share/doc/libvips/
COPY internal/playback/dovirpu/testdata/LICENSE-dovi_tool /usr/local/share/doc/dovi_tool/LICENSE
RUN ldconfig && ldd /usr/local/lib/libvips.so.42 > /tmp/vips-deps && \
    ! grep -q 'not found' /tmp/vips-deps && rm /tmp/vips-deps
EXPOSE 8080 8096 13378 8094/udp
# Silo runs database migrations before its HTTP listener starts, and an
# upgrade on a large library can migrate for many minutes. The start period
# covers the default 20-minute migration budget (SILO_MIGRATE_TIMEOUT) so a
# migrating server is not reported unhealthy and restarted mid-migration; the
# first passing check still marks it healthy at once. A deployment that raises
# SILO_MIGRATE_TIMEOUT should raise the start period to match.
HEALTHCHECK --interval=15s --timeout=5s --start-period=20m --retries=3 \
    CMD curl -f http://localhost:${PORT:-8080}/api/v1/health || exit 1

# PostgreSQL, and optional Redis and Meilisearch, for the omnibus image, which
# runs them beside Silo in one container supervised by s6-overlay. Each service
# runs as its own user and keeps its data under /config/<service>. A runtime
# dependency Silo itself needs belongs in runtime_deps.
FROM runtime_deps AS omnibus_deps
ARG S6_OVERLAY_VERSION=3.2.3.2
ARG S6_OVERLAY_NOARCH_SHA256=5379750ed30a84bbd2e2dd74847ba6b5bd29cd0b2e3ea2ec58049b57eb2eda12
ARG S6_OVERLAY_X86_64_SHA256=e6befcc96a437a3831386ecfc51808c5d3e939dc5fe3c02ae9284599e8aa2408
ARG S6_OVERLAY_AARCH64_SHA256=b17f17a82e7a515c682a91edaf2ffdabb73f891981b6c1fd712115693a2f8b4c
ARG PG_MAJOR=18
# Pinned: Meilisearch will not open data written by another version. See
# "Two versions are load-bearing" in docs/architecture/omnibus-image.md.
ARG MEILISEARCH_VERSION=v1.54.0
ARG MEILISEARCH_AMD64_SHA256=4c039396c19436c248d3429935559c990f6606d4ada781e7079325f32bbb7a3c
ARG MEILISEARCH_AARCH64_SHA256=b7817c408620383b56e5b516df5bcf55ed1267dc755cadb79e6f97038fcded7c

# Service accounts with fixed ids, created before the packages so the packages
# reuse them. /config/<service> then keeps a valid owner across image updates
# even if a later package takes the next free system id. The silo account is
# the only one remapped at start (PUID and PGID). Its home is /nonexistent:
# usermod -u re-owns every file in the account's home, and init-config already
# hands /config/silo over when the ids change. The scripts set HOME themselves.
RUN groupadd -r -g 999 postgres && \
    useradd -r -u 999 -g postgres -d /var/lib/postgresql -s /bin/bash -M postgres && \
    groupadd -r -g 998 redis && \
    useradd -r -u 998 -g redis -d /var/lib/redis -s /usr/sbin/nologin -M redis && \
    groupadd -r -g 997 meilisearch && \
    useradd -r -u 997 -g meilisearch -d /config/meilisearch -s /usr/sbin/nologin -M meilisearch && \
    groupadd -g 911 silo && \
    useradd -u 911 -g silo -d /nonexistent -s /usr/sbin/nologin -M silo

# PostgreSQL from the PostgreSQL apt repository that runtime_deps added, the
# same build the pgvector/pgvector image of the earlier multi-container Compose
# stack uses. create_main_cluster is turned off before postgresql-${PG_MAJOR} installs so
# the package does not create a cluster under /var/lib/postgresql; the data
# directory lives under /config/postgres instead. The cluster uses
# en_US.UTF-8, as that stack's does, so sorting matches. Debian trixie moved
# legacy IANA timezone links (such as Asia/Calcutta) into tzdata-legacy, which
# --no-install-recommends omits; PGDG PostgreSQL reads /usr/share/zoneinfo, so
# install tzdata-legacy alongside it so valid aliases resolve without error.
RUN apt-get update && \
    apt-get install -y --no-install-recommends locales xz-utils postgresql-common && \
    sed -i 's/^# *\(en_US.UTF-8 UTF-8\)/\1/' /etc/locale.gen && \
    locale-gen && \
    sed -ri 's/^#?(create_main_cluster)\s*=.*/\1 = false/' /etc/postgresql-common/createcluster.conf && \
    apt-get install -y --no-install-recommends \
      "postgresql-${PG_MAJOR}" "postgresql-${PG_MAJOR}-pgvector" redis-server tzdata-legacy && \
    rm -rf /var/lib/apt/lists/* /var/lib/postgresql /etc/postgresql

# s6-overlay
RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) s6_arch=x86_64; s6_sha="${S6_OVERLAY_X86_64_SHA256}" ;; \
      arm64) s6_arch=aarch64; s6_sha="${S6_OVERLAY_AARCH64_SHA256}" ;; \
      *) echo "unsupported TARGETARCH ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    base="https://github.com/just-containers/s6-overlay/releases/download/v${S6_OVERLAY_VERSION}"; \
    curl -fsSL -o /tmp/s6-noarch.tar.xz "${base}/s6-overlay-noarch.tar.xz"; \
    curl -fsSL -o /tmp/s6-arch.tar.xz "${base}/s6-overlay-${s6_arch}.tar.xz"; \
    echo "${S6_OVERLAY_NOARCH_SHA256}  /tmp/s6-noarch.tar.xz" | sha256sum -c -; \
    echo "${s6_sha}  /tmp/s6-arch.tar.xz" | sha256sum -c -; \
    tar -C / -Jxpf /tmp/s6-noarch.tar.xz; \
    tar -C / -Jxpf /tmp/s6-arch.tar.xz; \
    rm -f /tmp/s6-noarch.tar.xz /tmp/s6-arch.tar.xz

# Meilisearch
RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) meili_arch=amd64; meili_sha="${MEILISEARCH_AMD64_SHA256}" ;; \
      arm64) meili_arch=aarch64; meili_sha="${MEILISEARCH_AARCH64_SHA256}" ;; \
      *) echo "unsupported TARGETARCH ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /usr/local/bin/meilisearch \
      "https://github.com/meilisearch/meilisearch/releases/download/${MEILISEARCH_VERSION}/meilisearch-linux-${meili_arch}"; \
    echo "${meili_sha}  /usr/local/bin/meilisearch" | sha256sum -c -; \
    chmod 0755 /usr/local/bin/meilisearch

# Silo's state moves under /config: /var/lib/silo, which runtime_deps creates,
# becomes a link to /config/silo.
RUN rm -rf /var/lib/silo && \
    mkdir -p /config && \
    ln -s /config/silo /var/lib/silo

# Check the packaged Redis tools on each target architecture. Run offline
# as the service account and keep the fixtures out of the image layers.
RUN --network=none --mount=type=bind,source=omnibus,target=/mnt/omnibus \
    /bin/bash /mnt/omnibus/tests/redis-aof.sh

# Check the packaged PostgreSQL resolves legacy IANA timezone aliases (such as
# Asia/Calcutta) from /usr/share/zoneinfo. Run offline as the service account
# and keep the temporary cluster out of the image layers.
RUN --network=none --mount=type=bind,source=omnibus,target=/mnt/omnibus \
    /bin/bash /mnt/omnibus/tests/postgres-tzdata.sh

# The published image (docs/architecture/omnibus-image.md).
FROM omnibus_deps AS omnibus
# --link keeps these layers independent of the ones below, so assembling the
# image needs none of them. It does not follow symlinks in a destination path.
COPY --link omnibus/rootfs/ /
COPY --link --from=silo_dist /silo /usr/local/bin/silo
# Not run here: a Mac copies it out to run a transcode node with VideoToolbox.
COPY --link --chmod=0755 --from=node_darwin_dist /silo-darwin-arm64 /usr/share/silo/nodes/silo-darwin-arm64
ENV PATH="/usr/lib/postgresql/${PG_MAJOR}/bin:${PATH}" \
    PG_MAJOR="${PG_MAJOR}" \
    PUID=911 \
    PGID=911 \
    ENABLE_REDIS=false \
    ENABLE_MEILISEARCH=false \
    SILO_PLUGIN_CACHE_DIR=/config/silo/plugins \
    S6_CMD_WAIT_FOR_SERVICES_MAXTIME=0 \
    S6_BEHAVIOUR_IF_STAGE2_FAILS=2 \
    S6_VERBOSITY=1
VOLUME /config
ENTRYPOINT ["/init"]

# Silo without the bundled services, and the default target of a local build.
FROM runtime_deps AS runtime
COPY --link --from=silo_dist /silo /usr/local/bin/silo
# Not run here: a Mac copies it out to run a transcode node with VideoToolbox.
COPY --link --chmod=0755 --from=node_darwin_dist /silo-darwin-arm64 /usr/share/silo/nodes/silo-darwin-arm64
ENTRYPOINT ["silo"]
