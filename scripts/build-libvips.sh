#!/bin/sh
# Build against the same Debian release as the runtime. Bump both pins for
# security updates while Debian stable ships the older vector resize code.
set -eu
version=8.19.0
sha256=a2eb91459bd12bbe25c5a76e186efb410f56291bec4b8939a40f80228c153464

apt-get update
apt-get install -y --no-install-recommends \
    ca-certificates curl meson ninja-build pkg-config xz-utils \
    libcgif-dev libexif-dev libexpat1-dev libglib2.0-dev libheif-dev \
    libhwy-dev libimagequant-dev libjpeg-dev liblcms2-dev libpng-dev \
    librsvg2-dev libtiff-dev libwebp-dev zlib1g-dev
rm -rf /var/lib/apt/lists/*

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
curl -fsSL --retry 5 --retry-all-errors -o vips.tar.xz \
    "https://github.com/libvips/libvips/releases/download/v$version/vips-$version.tar.xz"
echo "$sha256  vips.tar.xz" | sha256sum -c -
tar -xf vips.tar.xz
cd "vips-$version"

# Require Highway and the artwork codecs. Link the loaders into libvips so
# the runtime needs no separate directory of versioned modules.
# bimg includes vips7compat.h, which 8.19 no longer installs by default.
meson setup build --prefix=/usr/local --libdir=lib --wrap-mode=nodownload \
    --buildtype=release --strip -Dauto_features=disabled -Dmodules=disabled \
    -Ddeprecated=true -Dcplusplus=false -Dexamples=false -Dman=false -Dpo=false -Dtests=false -Dtools=false \
    -Dhighway=enabled -Dcgif=enabled -Dexif=enabled -Dheif=enabled \
    -Dimagequant=enabled -Djpeg=enabled -Dlcms=enabled -Dpng=enabled \
    -Drsvg=enabled -Dtiff=enabled -Dwebp=enabled -Dzlib=enabled
meson compile -C build -j 4
meson install -C build --no-rebuild
# Keep the corresponding source and bundled component notices with the library.
doc=/usr/local/share/doc/libvips
install -Dm644 LICENSE "$doc/LICENSE"
install -m644 libvips/foreign/libnsgif/COPYING "$doc/libnsgif-COPYING"
install -m644 "$work/vips.tar.xz" "$doc/vips-$version.tar.xz"
ldconfig
pkg-config --exact-version="$version" vips
