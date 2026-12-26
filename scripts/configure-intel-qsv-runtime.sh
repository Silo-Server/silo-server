#!/bin/sh
# Image-build selection: keep the legacy Intel Media SDK runtime in
# /opt/silo-ffmpeg/lib for older Intel hardware; isolate modern Flex/DG2/Arc
# VPL (libmfx-gen) from the legacy Media SDK runtime when requested.
set -eu
qsv_runtime=${1-auto}
qsv_arch=${2:-}
qsv_legacy_dir=${3:-/opt/silo-ffmpeg/lib}
qsv_vpl_dir=${4:-/usr/lib/x86_64-linux-gnu}
case "$qsv_runtime" in
  auto) exit 0 ;;
  vpl) ;;
  *) printf '%s\n' 'INTEL_QSV_RUNTIME must be auto or vpl' >&2; exit 1 ;;
esac
if [ "$qsv_arch" != amd64 ]; then
  printf '%s\n' 'The VPL image option requires amd64 Intel graphics' >&2
  exit 1
fi
vpl_found=0
for candidate in "$qsv_vpl_dir"/libmfx-gen.so.* "$qsv_legacy_dir"/libmfx-gen.so.*; do
  if [ -f "$candidate" ]; then
    vpl_found=1
    break
  fi
done
if [ "$vpl_found" -ne 1 ]; then
  printf '%s\n' 'The modern Intel VPL GPU runtime (libmfx-gen) is missing' >&2
  exit 1
fi
# Keep the libvpl dispatcher, modern libmfx-gen runtime, iHD driver and their
# dependencies. Removing symlinks, versioned files, and legacy plugins prevents
# dispatcher fallback to Media SDK 1.35.
rm -rf "$qsv_legacy_dir"/libmfxhw64.so* "$qsv_legacy_dir"/mfx
rm -f "$(dirname "$qsv_legacy_dir")/share/mfx/plugins.cfg"
if [ "$qsv_legacy_dir" = "/opt/silo-ffmpeg/lib" ] && command -v ldconfig >/dev/null 2>&1; then
  ldconfig
fi
