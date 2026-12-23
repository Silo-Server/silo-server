#!/usr/bin/env bash
# Run a decoder's configure, build and link commands in a disposable source tree.
set -euo pipefail

src=${1:?decoder directory required}
wasm="$(cd "$src/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
work="$(cd "$work" && pwd -P)"
# In a Git subdirectory, git apply can skip every patch and still succeed.
# Keep the extracted source independent even if TMPDIR is in a checkout.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
export GIT_CEILING_DIRECTORIES="$work"
out="$work/out"
mkdir "$work/ffmpeg" "$out"

checksum() {
  if command -v sha256sum >/dev/null; then
    sha256sum "$@"
  else
    shasum -a 256 "$@"
  fi
}

if [[ -n "${FFMPEG_SOURCE_DIR:-}" ]]; then
  # Experiments must never refresh the release checksums.
  cp -R "$FFMPEG_SOURCE_DIR/." "$work/ffmpeg/"
else
  # Record inputs before compiling. Only publish the record after linking.
  recipe="wasm/${src##*/}"
  inputs=(wasm/ffmpeg-8.1.3.tar.xz wasm/build-decoder.sh "$recipe/build.sh" "$recipe/bridge.c")
  for patch in sao.patch ffmpeg.patch; do
    if [[ -f "$src/$patch" ]]; then inputs+=("$recipe/$patch"); fi
  done
  (cd "$wasm/.." && checksum "${inputs[@]}") > "$work/SHA256SUMS"
  tar -xJf "$wasm/ffmpeg-8.1.3.tar.xz" -C "$work/ffmpeg" --strip-components=1
  if [[ -f "$src/ffmpeg.patch" ]]; then
    (cd "$work/ffmpeg" && git apply "$src/ffmpeg.patch")
  fi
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
  (cd "$wasm/.." && ./node_modules/.bin/prettier --config .prettierrc --write "$out"/*.mjs)
fi

if [[ -n "${FFMPEG_SOURCE_DIR:-}" ]]; then
  mkdir -p "$wasm/relinked"
  mv "$out"/*.mjs "$out"/*.wasm "$wasm/relinked/"
else
  modules=src/player/engine/wasm
  (cd "$out" && export LC_ALL=C && checksum silo-*.mjs silo-*.wasm) |
    sed "s|  |  $modules/|" >> "$work/SHA256SUMS"
  mkdir -p "$wasm/../$modules"
  mv "$out"/*.mjs "$out"/*.wasm "$wasm/../$modules/"
  mv "$work/SHA256SUMS" "$src/SHA256SUMS"
fi
