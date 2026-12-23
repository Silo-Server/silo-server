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

# Allow CI to inject prebuilt frontend assets via a named `frontend_dist`
# context while local builds keep using the in-Docker frontend stage.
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
RUN --network=none go build ./internal/... ./migrations/... ./contracts/...
COPY cmd/ cmd/
COPY web/embed.go web/embed.go
COPY --from=frontend_dist / web/dist
# Link once, with the metadata for this image.
ARG BUILD_REVISION
ARG BUILD_DIRTY=false
ARG BUILD_NUMBER
ARG BUILD_DATE
RUN --network=none go build \
    -ldflags "-X github.com/Silo-Server/silo-server/internal/buildinfo.revisionOverride=${BUILD_REVISION} -X github.com/Silo-Server/silo-server/internal/buildinfo.dirtyOverride=${BUILD_DIRTY} -X github.com/Silo-Server/silo-server/internal/buildinfo.buildNumberOverride=${BUILD_NUMBER} -X github.com/Silo-Server/silo-server/internal/buildinfo.builtAtOverride=${BUILD_DATE}" \
    -o /silo ./cmd/silo/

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

# Stage 3: Runtime
# CI rebuilds this stage without the layer cache (no-cache-filters: runtime in
# trusted-linux-build.yml) so every image picks up Debian security updates; the
# upgrade covers packages already in the base image between Debian's refreshes
# of the trixie-slim tag. Update the pinned Intel packages and libvips separately.
FROM debian:trixie-slim AS runtime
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
ARG SILO_FFMPEG_VERSION=8.1.3-silo8
ARG SILO_FFMPEG_SHA256_AMD64=94006c913565b6f87836387e0344d86fafdd1eac85d9cf74a84d057ff0121ea1
ARG SILO_FFMPEG_SHA256_ARM64=bb49450970dbd0fb478d955cf240e0c568033694ee16c1cb502b4bc1e1f60149
# SHA-256 of the PGDG signing key file (primary key B97B0AFCAA1A47F044F244A07FCC7D46ACCC4CF8).
# The key comes from the same host as the packages, so pin it here.
ARG PGDG_KEY_SHA256=0144068502a1eddd2a0280ede10ef607d1ec592ce819940991203941564e8e76
# Backups run pg_dump and pg_restore on the API server (internal/backup), and
# pg_dump must be at least the database server's major version, so the
# PostgreSQL 18 client comes from the PostgreSQL apt repository, as the
# omnibus image's server does.
RUN apt-get update && \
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
      ocl-icd-libopencl1 mesa-va-drivers mesa-vulkan-drivers && \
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
COPY --from=build /silo /usr/local/bin/silo
# Not run here: a Mac copies it out to run a transcode node with VideoToolbox.
COPY --chmod=0755 --from=node_darwin_dist /silo-darwin-arm64 /usr/share/silo/nodes/silo-darwin-arm64
EXPOSE 8080 8096 13378 8094/udp
# Silo runs database migrations before its HTTP listener starts, and an
# upgrade on a large library can migrate for many minutes. The start period
# covers the default 20-minute migration budget (SILO_MIGRATE_TIMEOUT) so a
# migrating server is not reported unhealthy and restarted mid-migration; the
# first passing check still marks it healthy at once. A deployment that raises
# SILO_MIGRATE_TIMEOUT should raise the start period to match.
HEALTHCHECK --interval=15s --timeout=5s --start-period=20m --retries=3 \
    CMD curl -f http://localhost:${PORT:-8080}/api/v1/health || exit 1
ENTRYPOINT ["silo"]
