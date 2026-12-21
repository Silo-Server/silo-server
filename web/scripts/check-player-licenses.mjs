// Inspect the same dist/ that CI gives to Docker and the Go embed step.
import { createHash } from "node:crypto";
import { existsSync, readFileSync, readdirSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { brotliDecompressSync, gunzipSync } from "node:zlib";
import { ZipReader, Uint8ArrayReader, Uint8ArrayWriter } from "@zip.js/zip.js";
import { decoderMaterials } from "./player-licenses.ts";

const dist = new URL("../dist/", import.meta.url);
const encodings = [
  [".br", brotliDecompressSync],
  [".gz", gunzipSync],
];

// The Go handler can serve a precompressed copy instead of the raw file.
function read(file) {
  const bytes = readFileSync(new URL(file, dist));
  for (const [suffix, decompress] of encodings) {
    const sidecar = new URL(file + suffix, dist);
    if (existsSync(sidecar) && !bytes.equals(decompress(readFileSync(sidecar)))) {
      throw new Error(`Stale compressed player file: ${file}${suffix}`);
    }
  }
  return bytes;
}

const notice = read("licenses/player.txt").toString();
const archive = new ZipReader(new Uint8ArrayReader(read("licenses/player-source.zip")));
try {
  const files = new Map((await archive.getEntries()).map((entry) => [entry.filename, entry]));
  const { files: sources, modules } = decoderMaterials(
    fileURLToPath(new URL("..", import.meta.url)),
  );
  const required = [
    "README.txt",
    "hls.js/LICENSE",
    "web/.prettierrc",
    "web/wasm/licenses/Apache-2.0.txt",
    "mediabunny/LICENSE",
    "mediabunny/src/isobmff/isobmff-demuxer.ts",
    "web/wasm/licenses/LGPL-2.1.txt",
    "web/wasm/licenses/emscripten.txt",
    "web/patches/mediabunny@1.62.1.patch",
    ...sources.keys(),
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
  const listed = notice.match(/^[0-9a-f]{64}  silo-.*\.wasm$/gm) ?? [];
  const expected = Array.from(modules, ([name, digest]) => `${digest}  ${name}.wasm`);
  if (listed.join("\n") !== expected.join("\n")) {
    throw new Error("Decoder notice differs from the recorded build");
  }
  for (const file of decoders) {
    // Remove only Vite's eight-character asset hash and the extension.
    const name = file.replace(/-[\w-]{8}\.wasm$/, "");
    const digest = createHash("sha256")
      .update(read(`assets/${file}`))
      .digest("hex");
    if (modules.get(name) !== digest) throw new Error(`No matching source notice for ${file}`);
    modules.delete(name);
  }
  if (modules.size) throw new Error("Decoder listed in license notice is missing from the build");
  console.log(`Player notices and sources verified for ${decoders.length} decoder modules`);
} finally {
  await archive.close();
}
