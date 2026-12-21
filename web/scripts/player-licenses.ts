import { createHash } from "node:crypto";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { Uint8ArrayReader, Uint8ArrayWriter, ZipWriter } from "@zip.js/zip.js";
import type { Plugin } from "vite";

const noticePath = "licenses/player.txt";
const sourcePath = "licenses/player-source.zip";
const ffmpeg = "wasm/ffmpeg-8.1.3.tar.xz";
const ffmpegDigest = "7138d28c96d9d3e3af4ee3d8cad72741f8ffb40da90c1112235dea3ecd3178a3";
const wasm = "src/player/engine/wasm";
const bunny = "node_modules/mediabunny";

function sha256(bytes: Uint8Array) {
  return createHash("sha256").update(bytes).digest("hex");
}

// Use only named recipe inputs. A checksum file must never control which
// files the server offers for download.
const builds = [
  { recipe: "audio-decoders", modules: ["silo-audio-decoders"], patches: [] },
  {
    recipe: "hevc-decoder",
    modules: ["silo-hevc-decoder", "silo-hevc-decoder-mt"],
    patches: ["sao.patch"],
  },
];

export function decoderMaterials(root: string) {
  const files = new Map<string, Buffer>();
  const modules = new Map<string, string>();
  const modifications: string[] = [];
  function source(file: string) {
    const key = `web/${file}`;
    const bytes = files.get(key) ?? readFileSync(path.join(root, file));
    files.set(key, bytes);
    return bytes;
  }

  if (sha256(source(ffmpeg)) !== ffmpegDigest) {
    throw new Error("FFmpeg source archive checksum mismatch");
  }
  for (const build of builds) {
    const dir = `wasm/${build.recipe}`;
    const revision = `${wasm}/silo-${build.recipe}.ffmpeg-revision`;
    if (source(revision).toString().trim() !== "1041abdc962f4cc4f394aa8de9dc5236c0c3b9e7") {
      throw new Error(`Update the corresponding FFmpeg source for ${revision}`);
    }
    const inputs = [
      ffmpeg,
      "wasm/build-decoder.sh",
      `${dir}/build.sh`,
      `${dir}/bridge.c`,
      ...build.patches.map((patch) => `${dir}/${patch}`),
    ];
    const patch = `${dir}/ffmpeg.patch`;
    if (existsSync(path.join(root, patch))) {
      inputs.push(patch);
      modifications.push(`web/${patch}`);
    }
    const expected = inputs.map((file) => `${sha256(source(file))}  ${file}`);
    for (const name of build.modules) {
      for (const extension of ["mjs", "wasm"]) {
        const file = `${wasm}/${name}.${extension}`;
        const digest = sha256(readFileSync(path.join(root, file)));
        expected.push(`${digest}  ${file}`);
        if (extension === "wasm") modules.set(name, digest);
      }
    }

    // Compare against the compiler run before pairing a module with its source.
    const sums = `${dir}/SHA256SUMS`;
    if (
      !existsSync(path.join(root, sums)) ||
      source(sums).toString().trimEnd().split(/\r?\n/).sort().join("\n") !==
        expected.sort().join("\n")
    ) {
      throw new Error(
        `Source or output changed for silo-${build.recipe}. Rebuild with bash web/${dir}/build.sh`,
      );
    }
  }
  return { files, modules, modifications };
}

async function playerMaterials(root: string) {
  const read = (file: string) => readFileSync(path.join(root, file));
  const { files, modules, modifications } = decoderMaterials(root);
  for (const file of ["wasm/README.txt", ".prettierrc", "patches/mediabunny@1.62.1.patch"]) {
    files.set(`web/${file}`, read(file));
  }

  const sources = readdirSync(path.join(root, bunny, "src"), {
    recursive: true,
    withFileTypes: true,
  });
  const names = sources
    .filter(
      (entry) => entry.isFile() && (entry.name.endsWith(".ts") || entry.name === "tsconfig.json"),
    )
    .map((entry) =>
      path
        .relative(path.join(root, bunny), path.join(entry.parentPath, entry.name))
        .split(path.sep)
        .join("/"),
    );
  for (const file of ["package.json", "LICENSE", ...names.sort()]) {
    files.set(`mediabunny/${file}`, read(`${bunny}/${file}`));
  }

  const lines = [read("wasm/README.txt").toString()];
  for (const patch of modifications) lines.push(`Additional FFmpeg changes in ${patch}`);
  lines.push("SHA-256 of the decoder modules");
  for (const [name, digest] of modules) lines.push(`${digest}  ${name}.wasm`);
  lines.push(read(`${bunny}/LICENSE`).toString());
  const hlsNotice = read("node_modules/hls.js/LICENSE");
  files.set("hls.js/LICENSE", hlsNotice);
  lines.push("hls.js (https://github.com/video-dev/hls.js)", hlsNotice.toString());
  for (const name of [
    "Apache-2.0",
    "LGPL-2.1",
    "ffmpeg-bsd",
    "emscripten",
    "musl",
    "AGPL-3.0",
    "PLATFORM-EXCEPTION",
  ]) {
    const file = `wasm/licenses/${name}.txt`;
    const bytes = read(file);
    files.set(`web/${file}`, bytes);
    lines.push(name, bytes.toString());
  }

  const notice = Buffer.from(lines.join("\n"));
  const zip = new ZipWriter(new Uint8ArrayWriter(), { useWebWorkers: false });
  files.set("README.txt", notice);
  for (const [file, bytes] of files) {
    await zip.add(file, new Uint8ArrayReader(bytes), {
      level: file.endsWith(".xz") ? 0 : 6,
      lastModDate: new Date(2000, 0, 1),
      extendedTimestamp: false,
    });
  }
  return { [noticePath]: notice, [sourcePath]: await zip.close() };
}

export function playerLicenses(root: string): Plugin {
  return {
    name: "player-licenses",
    async generateBundle() {
      for (const [fileName, source] of Object.entries(await playerMaterials(root))) {
        this.emitFile({ type: "asset", fileName, source });
      }
    },
    configureServer(server) {
      // Concurrent requests share the package. Rebuild after a source change.
      let pending: ReturnType<typeof playerMaterials> | undefined;
      server.watcher.on("all", (_, file) => {
        if (file.includes("/wasm/") || file.includes("/patches/")) pending = undefined;
      });
      server.middlewares.use((req, res, next) => {
        const file = req.url?.split("?")[0]?.slice(1);
        if (file !== noticePath && file !== sourcePath) return next();
        pending ??= playerMaterials(root);
        void pending.then(
          (assets) => {
            res.setHeader(
              "Content-Type",
              file === noticePath ? "text/plain; charset=utf-8" : "application/zip",
            );
            res.end(assets[file]);
          },
          (error) => {
            pending = undefined;
            next(error);
          },
        );
      });
    },
  };
}
