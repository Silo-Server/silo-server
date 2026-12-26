#!/bin/sh
set -eu
root=$(CDPATH='' cd -- "$(dirname -- "$0")/../.." && pwd)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT HUP INT TERM
legacy_dir="$scratch/silo-lib"
vpl_dir="$scratch/sys-lib"
mkdir -p "$legacy_dir/mfx" "$scratch/share/mfx" "$vpl_dir/dri"
printf list > "$scratch/share/mfx/plugins.cfg"
printf legacy > "$legacy_dir/libmfxhw64.so.1.35"
ln -s libmfxhw64.so.1.35 "$legacy_dir/libmfxhw64.so.1"
printf plugin > "$legacy_dir/mfx/libmfx_hevcd_hw64.so"
printf modern > "$vpl_dir/libmfx-gen.so.1.2.14"
printf dispatcher > "$vpl_dir/libvpl.so.2"
printf driver > "$vpl_dir/dri/iHD_drv_video.so"
sh "$root/scripts/configure-intel-qsv-runtime.sh" auto amd64 "$legacy_dir" "$vpl_dir"
test -f "$legacy_dir/libmfxhw64.so.1.35"
test -f "$legacy_dir/mfx/libmfx_hevcd_hw64.so"
test -f "$scratch/share/mfx/plugins.cfg"
if sh "$root/scripts/configure-intel-qsv-runtime.sh" '' amd64 "$legacy_dir" "$vpl_dir"; then
 printf 'Empty runtime selection was accepted\n' >&2
 exit 1
fi
if sh "$root/scripts/configure-intel-qsv-runtime.sh" wrong amd64 "$legacy_dir" "$vpl_dir"; then exit 1; fi
test -f "$legacy_dir/libmfxhw64.so.1.35"
if sh "$root/scripts/configure-intel-qsv-runtime.sh" vpl arm64 "$legacy_dir" "$vpl_dir"; then exit 1; fi
test -f "$legacy_dir/libmfxhw64.so.1.35"
sh "$root/scripts/configure-intel-qsv-runtime.sh" vpl amd64 "$legacy_dir" "$vpl_dir"
test ! -e "$legacy_dir/libmfxhw64.so.1.35"
test ! -L "$legacy_dir/libmfxhw64.so.1"
test ! -e "$legacy_dir/mfx"
test ! -e "$scratch/share/mfx/plugins.cfg"
test "$(cat "$vpl_dir/libmfx-gen.so.1.2.14")" = modern
test "$(cat "$vpl_dir/libvpl.so.2")" = dispatcher
test "$(cat "$vpl_dir/dri/iHD_drv_video.so")" = driver
# A change in upstream packaging cannot silently produce an image with no VPL.
rm "$vpl_dir/libmfx-gen.so.1.2.14"
if sh "$root/scripts/configure-intel-qsv-runtime.sh" vpl amd64 "$legacy_dir" "$vpl_dir"; then exit 1; fi
printf 'Intel QSV runtime packaging selection passed\n'
