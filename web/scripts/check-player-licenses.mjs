// Inspect the same dist/ that CI gives to Docker and the Go embed step.
import { readFileSync, readdirSync } from "node:fs";
import { createHash } from "node:crypto";
import { ZipReader, Uint8ArrayReader, Uint8ArrayWriter } from "@zip.js/zip.js";

const dist = new URL("../dist/", import.meta.url);
const read = (file) => readFileSync(new URL(file, dist));
const notice = read("licenses/player.txt").toString();
const archive = new ZipReader(new Uint8ArrayReader(read("licenses/player-source.zip")));
try {
  const files = new Map((await archive.getEntries()).map((entry) => [entry.filename, entry]));
  const required = [
    "README.txt",
    "hls.js/LICENSE",
    "web/wasm/licenses/Apache-2.0.txt",
    "mediabunny/LICENSE",
    "mediabunny/src/isobmff/isobmff-demuxer.ts",
    "web/wasm/licenses/LGPL-2.1.txt",
    "web/wasm/licenses/emscripten.txt",
    "web/patches/mediabunny@1.62.1.patch",
    "web/wasm/build-decoder.sh",
    "web/wasm/ffmpeg-8.1.3.tar.xz",
    "web/wasm/audio-decoders/bridge.c",
    "web/wasm/audio-decoders/build.sh",
    "web/wasm/hevc-decoder/bridge.c",
    "web/wasm/hevc-decoder/build.sh",
    "web/wasm/hevc-decoder/sao.patch",
  ];
  for (const file of required) {
    if (!files.get(file)?.uncompressedSize) throw new Error(`Missing player source file: ${file}`);
  }
  // A complete directory can still hide a truncated archive or stale sources.
  for (const [name, entry] of files) {
    const bytes = await entry.getData(new Uint8ArrayWriter(), { checkSignature: true });
    const original =
      name === "README.txt"
        ? Buffer.from(notice)
        : readFileSync(
            new URL(
              name.startsWith("web/") ? `../../${name}` : `../node_modules/${name}`,
              import.meta.url,
            ),
          );
    if (!original.equals(bytes)) throw new Error(`Mismatched player source: ${name}`);
  }
  if (
    !read("index.html").includes("/licenses/player.txt") ||
    !notice.includes("/licenses/player-source.zip")
  ) {
    throw new Error("The player license and source links are missing from the release");
  }
  const decoders = readdirSync(new URL("assets/", dist)).filter((file) =>
    /^silo-.*\.wasm$/.test(file),
  );
  const expected = new Set(
    Array.from(notice.matchAll(/^([0-9a-f]{64})  silo-.*\.wasm$/gm), (match) => match[1]),
  );
  if (!expected.size) throw new Error("Missing decoder checksums in license notice");
  for (const file of decoders) {
    const digest = createHash("sha256")
      .update(read(`assets/${file}`))
      .digest("hex");
    if (!expected.delete(digest)) throw new Error(`No matching source notice for ${file}`);
  }
  if (expected.size) throw new Error("Decoder listed in license notice is missing from the build");
  console.log(`Player notices and sources verified for ${decoders.length} decoder modules`);
} finally {
  await archive.close();
}
