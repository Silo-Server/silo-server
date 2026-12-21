#!/usr/bin/env bash
# Build from the source supplied with the web player. See ../README.txt.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
bash "$here/../build-decoder.sh" "$here" <<'BUILD'
emconfigure ./configure \
  --target-os=none --arch=x86_32 --enable-cross-compile \
  --disable-asm --disable-x86asm --disable-inline-asm --disable-runtime-cpudetect \
  --disable-programs --disable-doc --disable-debug --disable-pthreads \
  --disable-all --disable-everything --disable-autodetect \
  --enable-avcodec --enable-decoder=hevc \
  --cc=emcc --cxx=em++ --ar=emar --ranlib=emranlib --nm=emnm \
  --extra-cflags="-DNDEBUG -O3 -flto -msimd128" --extra-ldflags="-O3 -flto"
emmake make -j"$jobs"
emcc "$src/bridge.c" libavcodec/libavcodec.a libavutil/libavutil.a -I. \
  -O3 -flto -msimd128 -s MODULARIZE=1 -s EXPORT_ES6=1 \
  -s EXPORT_NAME=createSiloHEVCDecoder \
  -s ALLOW_MEMORY_GROWTH=1 -s MAXIMUM_MEMORY=192MB -s ABORTING_MALLOC=0 \
  -s ENVIRONMENT=web,worker,node -s FILESYSTEM=0 -s MALLOC=emmalloc \
  -s SUPPORT_LONGJMP=0 -s EXPORTED_RUNTIME_METHODS=HEAPU8 \
  -s EXPORTED_FUNCTIONS=_malloc,_free \
  -o "$out/silo-hevc-decoder.mjs"
BUILD
