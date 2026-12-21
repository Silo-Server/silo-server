#!/usr/bin/env bash
# Run a decoder's configure, build and link commands in a disposable source tree.
set -euo pipefail

src=${1:?decoder directory required}
wasm="$(cd "$src/.." && pwd)"
out="$wasm/../src/player/engine/wasm"
if [[ -n "${FFMPEG_SOURCE_DIR:-}" ]]; then
  # Keep experimental libraries separate from the release and its source notice.
  out="$wasm/relinked"
fi
mkdir -p "$out"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/ffmpeg"
if [[ -n "${FFMPEG_SOURCE_DIR:-}" ]]; then
  cp -R "$FFMPEG_SOURCE_DIR/." "$work/ffmpeg/"
else
  tar -xJf "$wasm/ffmpeg-8.1.3.tar.xz" -C "$work/ffmpeg" --strip-components=1
fi
cat > "$work/compile.sh"
jobs=${JOBS:-4}
if [[ "${SILO_LOCAL_EMSDK:-}" == 1 ]]; then
  export src out jobs
  (cd "$work/ffmpeg" && bash -euo pipefail ../compile.sh)
else
  docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp \
    -v "$work:/work" -v "$src:/src:ro" -v "$out:/out" \
    -e src=/src -e out=/out -e jobs="$jobs" -w /work/ffmpeg \
    emscripten/emsdk:6.0.11 bash -euo pipefail ../compile.sh
fi
# Source recipients only need the compiler. In a checkout also match the
# formatting of the tracked JS glue.
if [[ -x "$wasm/../node_modules/.bin/prettier" ]]; then
  "$wasm/../node_modules/.bin/prettier" --write "$out"/silo-"${src##*/}"*.mjs
fi
