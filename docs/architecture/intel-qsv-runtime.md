# Intel QSV runtime packaging

The runtime image installs `silo-ffmpeg` under `/opt/silo-ffmpeg` alongside
Debian Trixie's Intel graphics packages (`libvpl2`, `libmfx-gen1.2`, and
`intel-media-va-driver-non-free`). On `amd64`, both Intel QSV runtimes are
present: the legacy Media SDK runtime (`/opt/silo-ffmpeg/lib/libmfxhw64.so*`,
registered via `/etc/ld.so.conf.d/silo-ffmpeg.conf`) and Debian's modern VPL
GPU runtime (`/usr/lib/x86_64-linux-gnu/libmfx-gen.so*`). FFmpeg links only the
`libvpl` dispatcher, which picks one of the two at run time.

The Dockerfile's `INTEL_QSV_RUNTIME` build argument chooses what the image keeps:

- `auto` (the default) leaves both runtimes installed. Older Intel graphics
  (Gen8–Gen11) that only Media SDK supports keep working.
- `vpl` (amd64 only) deletes `/opt/silo-ffmpeg/lib/libmfxhw64.so*` and its
  legacy plugins and refreshes `ldconfig`, so the dispatcher can only load the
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
runtime library is present, not how devices are opened or assigned.

## Override the OpenCL packages

Both Dockerfiles check every downloaded Intel package against
`scripts/intel-opencl.sha256` before installation. If you override an Intel
package version or compiler build, pass
`--build-arg INTEL_OPENCL_CHECKSUMS=path/to/checksums.sha256` as well.
Use a file in the build context with a verified SHA-256 digest and the exact
filename for each of the seven packages, in `sha256sum` format. An omitted
package or a different filename fails the build.
