// @vitest-environment node

// TODO: this file loads vite.config.ts, whose @tailwindcss/vite import calls
// node:module register at load time, which Vitest does not allow in VM
// contexts, so it runs on the threads pool (THREADS_TESTS in vite.config.ts).
// Make it VM-safe and drop it from that list.

import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { brotliDecompressSync, gunzipSync } from "node:zlib";
import type { Rollup } from "vite";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import {
  brotliQualityForAsset,
  catalogParts,
  extraMessageIdsIn,
  precompressStaticAssets,
} from "./vite.config";

/**
 * The Go frontend handler (internal/server/frontend.go) serves an /assets/
 * file's .br or .gz sidecar when the client accepts it, so any asset type this
 * plugin skips ships uncompressed.
 */
describe("precompressStaticAssets", () => {
  let dir: string;

  beforeEach(() => {
    dir = mkdtempSync(path.join(tmpdir(), "silo-precompress-"));
    mkdirSync(path.join(dir, "assets"));
  });

  afterEach(() => {
    rmSync(dir, { recursive: true, force: true });
  });

  async function writeBundle(files: Record<string, Buffer>) {
    for (const [fileName, bytes] of Object.entries(files)) {
      writeFileSync(path.join(dir, fileName), bytes);
    }
    const hook = precompressStaticAssets().writeBundle;
    if (typeof hook !== "function") throw new Error("writeBundle is not a plain hook");
    const bundle = Object.fromEntries(
      Object.keys(files).map((fileName) => [fileName, { fileName }]),
    );
    await hook.call(
      {} as Rollup.PluginContext,
      { dir } as Rollup.NormalizedOutputOptions,
      bundle as unknown as Rollup.OutputBundle,
    );
  }

  const compressible = Buffer.from("(module (func $render))\n".repeat(200));

  it("writes brotli and gzip sidecars for js, css, and wasm", async () => {
    const names = ["assets/app.js", "assets/app.css", "assets/jassub-worker-modern.wasm"];
    await writeBundle(Object.fromEntries(names.map((name) => [name, compressible])));

    for (const name of names) {
      const file = path.join(dir, name);
      expect(brotliDecompressSync(readFileSync(`${file}.br`)), `${name}.br`).toEqual(compressible);
      expect(gunzipSync(readFileSync(`${file}.gz`)), `${name}.gz`).toEqual(compressible);
    }
  });

  it("skips already-compressed fonts and files under the size floor", async () => {
    const files = {
      "assets/font.woff": compressible,
      "assets/font.woff2": compressible,
      "assets/tiny.wasm": compressible.subarray(0, 512),
    };
    await writeBundle(files);

    for (const name of Object.keys(files)) {
      expect(existsSync(path.join(dir, `${name}.br`)), `${name}.br`).toBe(false);
      expect(existsSync(path.join(dir, `${name}.gz`)), `${name}.gz`).toBe(false);
    }
  });

  it("uses quality 11 for eager chunks, css, wasm, and small js, and quality 10 for large lazy js", () => {
    const large = 1024 * 1024;
    expect(brotliQualityForAsset("assets/index-Abc123.js", large)).toBe(11);
    expect(brotliQualityForAsset("assets/vendor-react-Abc123.js", large)).toBe(11);
    expect(brotliQualityForAsset("assets/jassub-worker-modern.wasm", large * 2)).toBe(11);
    expect(brotliQualityForAsset("assets/index-Abc123.css", large)).toBe(11);
    expect(brotliQualityForAsset("assets/small-Abc123.js", 64 * 1024)).toBe(11);
    expect(brotliQualityForAsset("assets/ar-CqUlOaGF.js", large)).toBe(10);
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

  it("finds quoted ?part=extra ids and template prefixes that build them", () => {
    const code = [
      't("common.save")',
      "t('web.settings.playback.title')",
      't("web.settings.overlays.position.topLeft")',
      "t(`web.watchTogether.${area}.title`)",
      "t(`web.settings.overlays.${corner}`)",
    ].join(";");
    expect(extraMessageIdsIn(code, keys)).toEqual([
      "web.settings.playback.title",
      "web.watchTogether.${…}",
    ]);
  });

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
