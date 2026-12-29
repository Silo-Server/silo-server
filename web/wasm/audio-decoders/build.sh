#!/usr/bin/env bash
# Build from the source supplied with the web player. See ../README.txt.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
bash "$here/../build-decoder.sh" "$here" <<'BUILD'
emconfigure ./configure \
  --target-os=none \
  --arch=x86_32 \
  --enable-cross-compile \
  --disable-asm \
  --disable-x86asm \
  --disable-inline-asm \
  --disable-programs \
  --disable-doc \
  --disable-debug \
  --disable-all \
  --disable-everything \
  --disable-autodetect \
  --disable-pthreads \
  --disable-runtime-cpudetect \
  --enable-avcodec \
  --enable-decoder=ac3,eac3,dca,truehd,mlp \
  --cc=emcc \
  --cxx=em++ \
  --ar=emar \
  --ranlib=emranlib \
  --nm=emnm \
  --extra-cflags="-DNDEBUG -O3 -flto -msimd128" \
  --extra-ldflags="-O3 -flto" >/dev/null
emmake make -j"$jobs" >/dev/null
emcc "$src/bridge.c" \
  libavcodec/libavcodec.a \
  libavutil/libavutil.a \
  -I. \
  -O3 -flto -msimd128 \
  -s MODULARIZE=1 \
  -s EXPORT_ES6=1 \
  -s EXPORT_NAME=createSiloAudioDecoders \
  -s ALLOW_MEMORY_GROWTH=1 \
  -s ENVIRONMENT=web,worker,node \
  -s FILESYSTEM=0 \
  -s MALLOC=emmalloc \
  -s SUPPORT_LONGJMP=0 \
  -s EXPORTED_RUNTIME_METHODS=HEAPU8,HEAPF32 \
  -s EXPORTED_FUNCTIONS=_malloc,_free \
  -o "$out/silo-audio-decoders.mjs"
BUILD
