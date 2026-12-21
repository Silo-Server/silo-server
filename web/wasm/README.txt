Silo web player • licenses and corresponding source
===================================================

Download the source and build materials from this Silo server at
/licenses/player-source.zip. This document is available at /licenses/player.txt.
The archive includes the preferred source for modifying the components below.

Silo links FFmpeg 8.1.3 (https://ffmpeg.org/) into the WebAssembly audio and
HEVC decoders. FFmpeg is licensed under the GNU Lesser General Public License,
version 2.1 or later. The build includes libavcodec and libavutil without the
optional GPL components. You may modify the library, relink the modules and
reverse engineer them to debug your modifications. The license text follows.

The upstream source is the signed FFmpeg 8.1.3 release, corresponding to Git
commit 1041abdc962f4cc4f394aa8de9dc5236c0c3b9e7.
https://ffmpeg.org/releases/ffmpeg-8.1.3.tar.xz
SHA-256 7138d28c96d9d3e3af4ee3d8cad72741f8ffb40da90c1112235dea3ecd3178a3

On 2026-12-20 Silo modified the threaded HEVC decoder to defer sample
adaptive offset filtering on eligible non-reference pictures. The changes in
web/wasm/hevc-decoder/sao.patch are under the same LGPL terms. The C bridges
and Silo build scripts are under AGPL-3.0-or-later with the platform library
exception. The Silo repository is https://github.com/Silo-Server/silo-server.

The JavaScript runtime and WebAssembly support code use Emscripten 6.0.11,
including emmalloc and pthread support. Copyright 2010-2014, 2015 and 2018
The Emscripten Authors. The Emscripten, musl and additional FFmpeg notices
follow below.

Mediabunny 1.62.1, copyright 2026-present Vanilagy and contributors, is
licensed under the Mozilla Public License 2.0. Silo modified its MP4 demuxer
to recognize two additional HEVC sample entries. The archive contains the
installed, modified TypeScript tree in mediabunny/src, its license, and the
patch applied to the npm package. These changes remain under the MPL 2.0.
https://github.com/Vanilagy/mediabunny

Rebuild and relink
------------------

Unzip the download and run these commands from its root. Use Bash, tar
with xz support, sha256sum or shasum, and Docker (emscripten/emsdk:6.0.11).
Install Git if the build includes an ffmpeg.patch. To build without Docker,
activate Emscripten 6.0.11 with Git and make on PATH and set SILO_LOCAL_EMSDK=1.

    bash web/wasm/audio-decoders/build.sh
    bash web/wasm/hevc-decoder/build.sh

Each build extracts the archive and applies any ffmpeg.patch beside its
build script. The video build also applies sao.patch to the threaded
variant. Each build statically links the library with its bridge.c.
The .wasm and .mjs files go in web/src/player/engine/wasm. Compare the
.wasm hashes with the notice below. To match the formatting of the .mjs
files as well, install Prettier 3.8.1 and prettier-plugin-tailwindcss 0.6.14
in web before the build. The archive includes web/.prettierrc.

To experiment with a different source tree, extract and edit the library,
then repeat the build commands with FFMPEG_SOURCE_DIR set.

    tar -xJf web/wasm/ffmpeg-8.1.3.tar.xz
    export FFMPEG_SOURCE_DIR="$PWD/ffmpeg-8.1.3"

This uses your tree in place of the archive and ffmpeg.patch. The threaded
build still applies sao.patch. The outputs go in web/wasm/relinked.
The web build rejects modules copied over the release files without
their matching sources.

To use your changes in Silo, start with a checkout of the version you run.
See DEVELOPMENT.md for prerequisites. Save your changes against the original
archive as a patch that git apply can read in the FFmpeg source directory.
Save the patch as ffmpeg.patch beside each affected build.sh. Include
any earlier changes from that patch. Mark each modified file with the
change and its date. Update the notices, unset FFMPEG_SOURCE_DIR and
rebuild. For an audio change, run these commands.

    unset FFMPEG_SOURCE_DIR
    bash web/wasm/audio-decoders/build.sh
    make build
    (cd web && pnpm run budget:check)

Keep the patch, generated modules and SHA256SUMS together. The web build
checks them and includes the patch and checksums in the source download.

These notices describe software copyright licenses. They do not certify
codec patent coverage or authorize use of third-party logos.
