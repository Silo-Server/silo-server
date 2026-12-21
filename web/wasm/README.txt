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

The audio and single-threaded video builds use unmodified FFmpeg. On
2026-12-20 Silo modified the threaded HEVC decoder to defer sample adaptive
offset filtering on eligible non-reference pictures. The changes in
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

Unzip the download and run these commands from its root with Bash, tar with
xz support and Docker. Docker uses the emscripten/emsdk:6.0.11 image.
Alternatively, activate the matching Emscripten SDK with Git and make on
PATH and set SILO_LOCAL_EMSDK=1 in the environment.

    bash web/wasm/audio-decoders/build.sh
    bash web/wasm/hevc-decoder/build.sh

Each script extracts the included source in a temporary directory. To use
your own modified library, first run these commands, then edit the extracted
files and run the build commands again.

    tar -xJf web/wasm/ffmpeg-8.1.3.tar.xz
    export FFMPEG_SOURCE_DIR="$PWD/ffmpeg-8.1.3"

The video build applies sao.patch only to the threaded variant. Adjust that
patch as needed for your changes. Both builds compile the supplied bridge.c
and statically link it to your library. The generated .wasm and .mjs files
are in web/src/player/engine/wasm for the included release or web/wasm/relinked
for a library from FFMPEG_SOURCE_DIR. To use them in Silo, replace the matching
files in a checkout of the Silo version you run and rebuild the web app and
server with make build. See DEVELOPMENT.md in the Silo repository for the
build prerequisites. Keep the notices, source and version information in
sync if you redistribute a modified build.

These notices describe software copyright licenses. They do not certify
codec patent coverage or authorize use of third-party logos.
