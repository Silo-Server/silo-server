#!/usr/bin/env bash
# Requires Docker and installed web dependencies for formatting the JS glue.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp \
  -v "${here}:/src:ro" -v "${here}/../../src/player/engine/wasm:/out" \
  emscripten/emsdk:6.0.11 bash -euo pipefail -c '
    cd /tmp
    git clone --quiet --depth 1 --branch n8.1.3 https://github.com/FFmpeg/FFmpeg.git ffmpeg
    cd ffmpeg
    test "$(git rev-parse HEAD)" = 1041abdc962f4cc4f394aa8de9dc5236c0c3b9e7
    emconfigure ./configure \
      --target-os=none --arch=x86_32 --enable-cross-compile \
      --disable-asm --disable-x86asm --disable-inline-asm --disable-runtime-cpudetect \
      --disable-programs --disable-doc --disable-debug --disable-pthreads \
      --disable-all --disable-everything --disable-autodetect \
      --enable-avcodec --enable-decoder=hevc \
      --cc=emcc --cxx=em++ --ar=emar --ranlib=emranlib --nm=emnm \
      --extra-cflags="-DNDEBUG -O3 -flto -msimd128" --extra-ldflags="-O3 -flto"
    emmake make -j"$(nproc)"
    emcc /src/bridge.c libavcodec/libavcodec.a libavutil/libavutil.a -I. \
      -O3 -flto -msimd128 -s MODULARIZE=1 -s EXPORT_ES6=1 \
      -s EXPORT_NAME=createSiloHEVCDecoder \
      -s ALLOW_MEMORY_GROWTH=1 -s MAXIMUM_MEMORY=192MB -s ABORTING_MALLOC=0 \
      -s ENVIRONMENT=web,worker,node -s FILESYSTEM=0 -s MALLOC=emmalloc \
      -s SUPPORT_LONGJMP=0 -s EXPORTED_RUNTIME_METHODS=HEAPU8 \
      -s EXPORTED_FUNCTIONS=_malloc,_free \
      -o /out/silo-hevc-decoder.mjs
    git rev-parse HEAD > /out/silo-hevc-decoder.ffmpeg-revision
  '
pnpm --dir "${here}/../.." exec prettier --write src/player/engine/wasm/silo-hevc-decoder.mjs
