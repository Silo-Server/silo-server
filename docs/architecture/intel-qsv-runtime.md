# Intel QSV runtime packaging

The runtime image installs `silo-ffmpeg` under `/opt/silo-ffmpeg` alongside
Debian's Intel graphics packages. `libvpl2` comes from Trixie. `libmfx-gen1.2`,
`intel-media-va-driver-non-free`, and the `libva` and `libigdgmm12` versions the
driver needs are newer Debian builds pinned by version and SHA-256, because
Trixie's driver cannot encode H.264, HEVC, or AV1 on Panther Lake. Their exact
`libva2` version means an image built on this one cannot install Trixie's
`libva-x11-2` or `libva-wayland2`, which `vainfo` and Debian's `ffmpeg` need.

On `amd64`, both Intel QSV runtimes are present: the legacy Media SDK runtime
(`/opt/silo-ffmpeg/lib/libmfxhw64.so*`, registered via
`/etc/ld.so.conf.d/silo-ffmpeg.conf`) and Debian's modern VPL GPU runtime
(`/usr/lib/x86_64-linux-gnu/libmfx-gen.so*`). FFmpeg links only the `libvpl`
dispatcher, which picks one of the two at run time.

The build downloads each pinned package from `deb.debian.org` while Debian still
carries that version, and otherwise from the pinned `snapshot.debian.org`
timestamp. The checksum manifest applies to both sources. Debian updates do not
reach the pinned packages. Bump their versions, the snapshot timestamp, and
`scripts/intel-media.sha256` by hand in both Dockerfiles, and drop the pins once
the base image's Debian release ships a new enough driver.

The dispatcher scans a fixed list of directories. Both images set
`ONEVPL_SEARCH_PATH=/opt/silo-ffmpeg/lib` so it can find the legacy runtime.
For a host install, `playback.PrepareFFmpegEnvironment` adds that path when
the legacy library exists and the variable is unset.

The Dockerfile's `INTEL_QSV_RUNTIME` build argument chooses what the image keeps.

- `auto` (the default) leaves both runtimes installed. Older Intel graphics
  (Gen8–Gen11) that only Media SDK supports keep working.
- `vpl` (amd64 only) deletes `/opt/silo-ffmpeg/lib/libmfxhw64.so*` and its
  legacy plugins and their list, then refreshes `ldconfig`, so the dispatcher can only load the
  VPL runtime. It keeps the dispatcher, `libmfx-gen`, the non-free iHD driver,
  and their dependencies. On an isolated, non-first Intel Flex render device
  the dispatcher was measured selecting Media SDK 1.35, which then failed QSV
  device initialization; without it, the dispatcher selected VPL and encoded.

`scripts/configure-intel-qsv-runtime.sh` does the selection. It fails the build
on any other value, and a `vpl` build fails on another architecture or when
`libmfx-gen.so.*` is missing, so a packaging change cannot produce a VPL image
without the modern runtime. The image's `io.silo.intel-qsv-runtime` label
records the choice. CI never builds a `vpl` image, so it runs
`scripts/tests/intel-qsv-runtime.sh` on every change instead.

The default stays `auto` because Intel's
[dispatcher hardware matrix](https://github.com/intel/libvpl#dispatcher-behavior-when-targeting-intel-gpus)
lists platforms that only Media SDK supports. Every QSV command still initializes
hardware through `tonemap.QSVInitDeviceArgs`; the build argument changes which
runtime library is present.

## Driver variables from earlier images

The previous package used `LIBVA_DRIVER_NAME_JELLYFIN` and shipped drivers
in `/usr/lib/jellyfin-ffmpeg/lib/dri`. The system libva reads
`LIBVA_DRIVER_NAME` and `LIBVA_DRIVERS_PATH`. At startup the server copies
the old driver name when the standard variable has no value. It removes
the old directory from the search path when that directory is missing.
It logs a warning about each change and any conflicting driver names.

## Override the Intel packages

Both Dockerfiles check every downloaded Intel package before installation:
the media driver packages against `scripts/intel-media.sha256` and the OpenCL
packages against `scripts/intel-opencl.sha256`. If you override a package
version or compiler build, pass `--build-arg INTEL_MEDIA_CHECKSUMS=` or
`--build-arg INTEL_OPENCL_CHECKSUMS=` with a replacement manifest as well.
Use a file in the build context with a verified SHA-256 digest and the exact
filename for each package in that group, in `sha256sum` format. If the pinned
snapshot lacks a media package version you choose, also set `DEBIAN_SNAPSHOT`
to a timestamp that has it. An omitted package or a different filename fails
the build.
