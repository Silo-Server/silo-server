# Audio decoders for the browser decode engine

FFmpeg's AC-3, E-AC-3, DTS (including DTS-HD MA), TrueHD and MLP decoders,
compiled to WebAssembly for the web player's browser decode engine
(see `docs/architecture/web-decode-engine.md`).

- `bridge.c` is the C interface the engine's worker calls: open a decoder,
  send a packet, receive frames converted to planar float32 with their channel
  mask and timestamp.
- `build.sh` builds FFmpeg at a pinned release with only those decoders and
  links the bridge, using the `emscripten/emsdk` Docker image. It writes
  `web/src/player/engine/wasm/silo-audio-decoders.{mjs,wasm}` from the FFmpeg
  release identified by `silo-audio-decoders.ffmpeg-revision`. The [rebuild
  instructions](../README.txt) cover modified libraries and local Emscripten.

The outputs are committed, so `pnpm build` never needs Emscripten. After a
change to the source, patches, bridge or build scripts, rebuild and commit
`SHA256SUMS` with the outputs. Run the decoder tests before submitting:

```sh
web/wasm/audio-decoders/build.sh
cd web && pnpm vitest run src/player/engine/ffmpegAudioDecoder.test.ts
```

FFmpeg is LGPL-2.1-or-later; see `THIRD_PARTY_NOTICES.md`.
