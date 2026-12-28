// @vitest-environment node

// TODO: this file loads vite.config.ts, whose @tailwindcss/vite import calls
// node:module register at load time, which Vitest does not allow in VM
// contexts, so it runs on the threads pool (THREADS_TESTS in vite.config.ts).
// Make it VM-safe and drop it from that list.

import { randomBytes } from "node:crypto";
import {
  cpSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { brotliCompressSync, brotliDecompressSync, gunzipSync, gzipSync } from "node:zlib";
import type { ResolvedConfig, Rollup } from "vite";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { playerLicenses } from "./scripts/player-licenses";
import { catalogParts, extraMessageIdsIn, precompressStaticAssets } from "./vite.config";

it.each([
  // An empty custom section changes the build while leaving the WASM valid.
  ["src/player/engine/wasm/silo-audio-decoders.wasm", Buffer.from([0, 1, 0])],
  ["wasm/audio-decoders/ffmpeg.patch", "unbuilt patch\n"],
] as const)("refuses to publish a decoder after a change to %s", async (file, change) => {
  const root = mkdtempSync(path.join(tmpdir(), "silo-player-license-"));
  try {
    for (const input of [".prettierrc", "wasm", "patches", "src/player/engine/wasm"]) {
      cpSync(path.join(import.meta.dirname, input), path.join(root, input), {
        recursive: true,
        filter: (file) => path.basename(file) !== "relinked",
      });
    }
    symlinkSync(
      path.join(import.meta.dirname, "node_modules"),
      path.join(root, "node_modules"),
      "junction",
    );
    writeFileSync(path.join(root, file), change, { flag: "a" });
    const { generateBundle } = playerLicenses(root);
    if (typeof generateBundle !== "function") throw new Error("Missing license build hook");
    const ctx = { emitFile: () => "" } as unknown as Rollup.PluginContext;
    await expect(
      generateBundle.call(ctx, {} as Rollup.NormalizedOutputOptions, {}, true),
    ).rejects.toThrow(/silo-audio-decoders.*rebuild/i);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

/**
 * The Go frontend handler (internal/server/frontend.go) serves a file's .br or
 * .gz sidecar when the client accepts it, so any file type this plugin skips
 * ships uncompressed.
 */
describe("precompressStaticAssets", () => {
  let dir: string;

  beforeEach(() => {
    dir = mkdtempSync(path.join(tmpdir(), "silo-precompress-"));
  });

  afterEach(() => {
    rmSync(dir, { recursive: true, force: true });
  });

  async function build(files: Record<string, Buffer>, cacheDir?: string) {
    for (const [fileName, bytes] of Object.entries(files)) {
      mkdirSync(path.dirname(path.join(dir, fileName)), { recursive: true });
      writeFileSync(path.join(dir, fileName), bytes);
    }
    const plugin = precompressStaticAssets(cacheDir);
    const { configResolved, closeBundle } = plugin;
    if (typeof configResolved !== "function" || typeof closeBundle !== "function") {
      throw new Error("precompressStaticAssets hooks are not plain functions");
    }
    await configResolved.call(
      {} as never,
      { root: dir, build: { outDir: "." } } as unknown as ResolvedConfig,
    );
    await closeBundle.call({} as Rollup.PluginContext);
  }

  const compressible = Buffer.from("(module (func $render))\n".repeat(200));

  it("replaces or removes the sidecars an earlier build left in the output", async () => {
    const stale = Buffer.from("an earlier build's sidecar");
    await build({
      // Now under the 1 KiB floor.
      "sw.js": compressible.subarray(0, 512),
      "sw.js.br": stale,
      "sw.js.gz": stale,
      // Its sidecars would now be no smaller.
      "vendor/random.mjs": randomBytes(4096),
      "vendor/random.mjs.br": stale,
      "vendor/random.mjs.gz": stale,
      "assets/app.js": compressible,
      "assets/app.js.br": stale,
      "assets/app.js.gz": stale,
    });

    expect(brotliDecompressSync(readFileSync(path.join(dir, "assets/app.js.br")))).toEqual(
      compressible,
    );
    expect(gunzipSync(readFileSync(path.join(dir, "assets/app.js.gz")))).toEqual(compressible);
    // No other sidecar, and no temporary file, is left.
    expect(readdirSync(dir, { recursive: true }).sort()).toEqual([
      "assets",
      "assets/app.js",
      "assets/app.js.br",
      "assets/app.js.gz",
      "sw.js",
      "vendor",
      "vendor/random.mjs",
    ]);
  });

  it("never ships a cached copy that does not match the file", async () => {
    const cacheDir = mkdtempSync(path.join(tmpdir(), "silo-precompress-cache-"));
    try {
      await build({ "assets/app.js": compressible }, cacheDir);
      const copies = readdirSync(cacheDir);
      expect(copies).toHaveLength(2);
      const wrong = Buffer.from("another file");
      for (const name of copies) {
        writeFileSync(
          path.join(cacheDir, name),
          name.endsWith(".br") ? brotliCompressSync(wrong) : gzipSync(wrong),
        );
      }

      await build({ "assets/app.js": compressible }, cacheDir);
      expect(brotliDecompressSync(readFileSync(path.join(dir, "assets/app.js.br")))).toEqual(
        compressible,
      );
      expect(gunzipSync(readFileSync(path.join(dir, "assets/app.js.gz")))).toEqual(compressible);
    } finally {
      rmSync(cacheDir, { recursive: true, force: true });
    }
  });
});

/** Admin text must stay out of the launch bundle, and no message may fall in neither part. */
describe("catalogParts", () => {
  let dir: string;

  beforeEach(() => {
    dir = mkdtempSync(path.join(tmpdir(), "silo-catalog-parts-"));
    mkdirSync(path.join(dir, "src", "locales"), { recursive: true });
  });

  afterEach(() => {
    rmSync(dir, { recursive: true, force: true });
  });

  async function load(id: string): Promise<unknown> {
    const hook = catalogParts().load;
    if (typeof hook !== "function") throw new Error("load is not a plain hook");
    const context = { addWatchFile: () => {} } as unknown as Rollup.PluginContext;
    const code = await hook.call(context, id);
    return typeof code === "string" ? JSON.parse(code) : code;
  }

  it("splits web.admin.* and lazy extra namespaces cleanly from the core app part", async () => {
    const file = path.join(dir, "src", "locales", "en.json");
    writeFileSync(
      file,
      JSON.stringify({
        "common.save": [1],
        "web.admin.users.title": [2],
        "web.administer": [3],
        "web.settings.playback.title": [4],
        "web.settings.overlays.position.topLeft": [5],
        "web.watchTogether.lobby.title": [6],
        "web.player.bar.play": [7],
        "web.player.audioMenu.heading": [8],
      }),
    );
    expect(await load(`${file}?part=app`)).toEqual({
      "common.save": [1],
      "web.administer": [3],
      "web.settings.overlays.position.topLeft": [5],
      "web.player.bar.play": [7],
    });
    expect(await load(`${file}?part=extra`)).toEqual({
      "web.settings.playback.title": [4],
      "web.watchTogether.lobby.title": [6],
      "web.player.audioMenu.heading": [8],
    });
    expect(await load(`${file}?part=admin`)).toEqual({ "web.admin.users.title": [2] });
    expect(await load(file)).toBeNull();
  });
});

describe("extraMessageIdsIn", () => {
  const keys = [
    "common.save",
    "error.field.required",
    "web.settings.playback.title",
    "web.settings.overlays.position.topLeft",
    "web.watchTogether.lobby.title",
  ];

  it("fails a computed id that could resolve to the extra part unless it is allowed", () => {
    const code = [
      // scope = "settings" makes this web.settings.playback.title.
      "t(`web.${scope}.playback.title`)",
      't("web.settings." + field)',
      // suffix = ".settings.playback.title" or ".title" builds the same id.
      "t(`web${suffix}`)",
      't("web.settings.playback" + suffix)',
      // Every id these can build is in the app part.
      "t(`error.field.${code}`)",
      "t(`web.settings.overlays.${corner}`)",
      't("error" + suffix)',
    ].join(";");
    expect(extraMessageIdsIn(code, keys)).toEqual([
      "web${…}",
      "web.${…}",
      "web.settings.${…}",
      "web.settings.playback${…}",
    ]);
    expect(
      extraMessageIdsIn(code, keys, ["web", "web.", "web.settings.", "web.settings.playback"]),
    ).toEqual([]);
  });
});
