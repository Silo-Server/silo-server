import { createHash } from "node:crypto";
import { existsSync, readdirSync, readFileSync, renameSync, rmdirSync } from "node:fs";
import { mkdir, readdir, readFile, rename, rm, stat, writeFile } from "node:fs/promises";
import { promisify } from "node:util";
import { brotliCompress, brotliDecompress, constants, gunzip, gzip } from "node:zlib";
import { defineConfig, loadEnv, transformWithEsbuild, type Plugin } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import path from "path";
import os from "os";
import { playerLicenses } from "./scripts/player-licenses";
import { configDefaults } from "vitest/config";

/// <reference types="vitest" />

const PRECOMPRESS_MIN_BYTES = 1024;
// Large lazy JS chunks (primarily the precompiled non-core locale catalogs)
// compress with Brotli quality 10 rather than 11: ~10% smaller than quality 6
// (~1.1 MiB off the embedded bundle) while adding only a few seconds to release
// builds (the Web CI job skips precompression via SILO_SKIP_PRECOMPRESS=1).
// Keep quality 11 for the launch chunks, CSS, WASM, and smaller JS chunks.
const BROTLI_FAST_JS_MIN_BYTES = 512 * 1024;
const BROTLI_QUALITY_MAX = 11;
const BROTLI_QUALITY_LARGE_LAZY_JS = 10;
const EAGER_OR_VENDOR_CHUNK = /(?:^|[\\/])(?:index|vendor-react)-[A-Za-z0-9_-]+\.js$/;

function brotliQualityForAsset(fileName: string, byteLength: number): number {
  if (
    fileName.endsWith(".js") &&
    byteLength >= BROTLI_FAST_JS_MIN_BYTES &&
    !EAGER_OR_VENDOR_CHUNK.test(fileName)
  ) {
    return BROTLI_QUALITY_LARGE_LAZY_JS;
  }
  return BROTLI_QUALITY_MAX;
}

// These tests need isolation between files or Node APIs unavailable in VM
// contexts. They run on the threads pool and everything else on vmThreads.
// TODO: make each one VM-safe (see the TODO in the file) and empty this list.
const THREADS_TESTS = [
  // With one worker vmThreads runs these suites in the same VM. The first
  // request mock then answers later suites' guarded reads without their
  // ETags. Keep each TV admin page and write suite in its own context.
  "src/pages/admin-tv/**/*.test.tsx",
  "src/pages/admin-tv/channelSave.test.ts",
  // These suites each mock the same request client. A shared VM can route
  // a watchlist write to another suite's mock instead of its pending request.
  "src/hooks/queries/watchlist.test.tsx",
  "src/components/MediaItemMenu.profileSwitch.test.tsx",
  "src/pages/Catalog.watchlist.test.tsx",
  "src/pages/ItemDetail/components/EpisodeCard.test.tsx",
  "src/api/v2/request.deadline.test.ts",
  "src/player/client-context-v3.test.ts",
  "src/player/player-auth-refresh.test.ts",
  "src/hooks/queries/authCore.v2.test.ts",
  "vite.config.test.ts",
];

// React and the router change far less often than the app, so they get a chunk
// of their own. Its content hash then survives most Silo upgrades, and browsers
// keep it cached instead of downloading React again with every release. Rollup
// adds the static dependencies of these packages to the chunk by itself, so
// the list names only the packages the app imports.
//
// The hash still changes when these packages change, when the app starts
// using an export of theirs that no app chunk used before, and when app code
// starts needing a CommonJS interop helper the chunk does not export yet
// (React is CommonJS, so Rollup's shared helpers live in this chunk).
// scripts/check-bundle-budget.mjs fails if a config change leaves the chunk
// importing another chunk, which would tie its hash to that chunk's.
const VENDOR_PACKAGES = /[\\/]node_modules[\\/](?:react|react-dom|scheduler|react-router)[\\/]/;

function vendorChunk(id: string): string | undefined {
  return VENDOR_PACKAGES.test(id) ? "vendor-react" : undefined;
}

const brotliCompressAsync = promisify(brotliCompress);
const brotliDecompressAsync = promisify(brotliDecompress);
const gzipAsync = promisify(gzip);
const gunzipAsync = promisify(gunzip);

// Formats that are not compressed already. WASM compresses well (the JASSUB
// subtitle renderer shrinks from 2.1 MB to 0.7 MB with brotli), and so do the
// PDF.js worker, its TrueType standard fonts and favicon.ico. WOFF/WOFF2
// fonts and images are compressed already, and brotli shrinks PDF.js's binary
// CMaps (.bcmap) by 28% and its Type 1 fonts (.pfb) by 15%, so their sidecars
// would mostly add weight to the binary.
const PRECOMPRESSIBLE = /\.(?:css|ico|js|json|mjs|otf|svg|ttf|txt|wasm|webmanifest|xml)$/;

/**
 * Writes .br and .gz sidecars next to every compressible file in the build
 * output, including the files Vite copies from public/, so the Go frontend
 * handler (internal/server/frontend.go) can serve them without compressing
 * at request time. A sidecar no smaller than its file is not written.
 *
 * An output directory reused from an earlier build may still hold that
 * build's sidecars, which the server would serve for the new file, so every
 * sidecar of a compressible file is rewritten or removed.
 *
 * Compressing takes longer than the rest of the build, and most files are the
 * same from one commit to the next. With cacheDir set, the build reuses the
 * compressed copies an earlier build left there, named by the file's hash, and
 * keeps only the ones it used. A copy counts only if it decompresses to the
 * file.
 */
// Exported for vite.config.test.ts.
export function precompressStaticAssets(cacheDir?: string): Plugin {
  let outDir = "";

  async function reuseOrCompress(
    bytes: Buffer,
    cacheName: string,
    compress: () => Promise<Buffer>,
    decompress: (encoded: Buffer) => Promise<Buffer>,
  ): Promise<Buffer> {
    if (!cacheDir) return compress();
    const cachePath = path.join(cacheDir, cacheName);
    try {
      const encoded = await readFile(cachePath);
      if (bytes.equals(await decompress(encoded))) return encoded;
    } catch {
      // Not cached, or damaged: compress it again.
    }
    const encoded = await compress();
    await writeFile(cachePath, encoded);
    return encoded;
  }

  return {
    name: "precompress-static-assets",
    apply: "build",
    configResolved(config) {
      outDir = path.resolve(config.root, config.build.outDir);
    },
    // closeBundle runs after every plugin's writeBundle, so the walk sees the
    // finished output: Rollup's chunks, the copied public/ files, and no Vite
    // manifest (moveManifestOutOfDist has moved it out by then).
    async closeBundle(error) {
      if (error) return;
      const entries = await readdir(outDir, { recursive: true, withFileTypes: true });
      const cached = new Set<string>();
      if (cacheDir) await mkdir(cacheDir, { recursive: true });

      // The async zlib calls run on the libuv thread pool, so files compress
      // in parallel. Brotli-11 on the two 2 MB JASSUB WASM files alone takes
      // longer than every JS and CSS file together, so compressing one file
      // at a time would roughly double this step.
      await Promise.all(
        entries.map(async (entry) => {
          if (!entry.isFile() || !PRECOMPRESSIBLE.test(entry.name)) return;

          const filePath = path.join(entry.parentPath, entry.name);
          const bytes = await readFile(filePath);
          // Writes the sidecar when encoded is smaller than the file, and
          // otherwise removes any sidecar an earlier build left.
          const replaceSidecar = async (suffix: string, encoded?: Buffer) => {
            const sidecarPath = filePath + suffix;
            if (encoded === undefined || encoded.byteLength >= bytes.byteLength) {
              await rm(sidecarPath, { force: true });
              return;
            }
            // Renamed into place, so an interrupted build cannot leave a
            // truncated sidecar. The temporary name ends in the suffix too,
            // and the server answers 404 for every such path.
            const tempPath = `${filePath}.tmp${suffix}`;
            await writeFile(tempPath, encoded);
            await rename(tempPath, sidecarPath);
          };
          if (bytes.byteLength < PRECOMPRESS_MIN_BYTES) {
            await Promise.all([replaceSidecar(".br"), replaceSidecar(".gz")]);
            return;
          }

          const quality = brotliQualityForAsset(entry.name, bytes.byteLength);
          const hash = createHash("sha256").update(bytes).digest("hex");
          const brName = `${hash}.${quality}.br`;
          const gzName = `${hash}.gz`;
          cached.add(brName).add(gzName);
          const [br, gz] = await Promise.all([
            reuseOrCompress(
              bytes,
              brName,
              () =>
                brotliCompressAsync(bytes, {
                  params: { [constants.BROTLI_PARAM_QUALITY]: quality },
                }),
              brotliDecompressAsync,
            ),
            reuseOrCompress(bytes, gzName, () => gzipAsync(bytes, { level: 9 }), gunzipAsync),
          ]);
          await Promise.all([replaceSidecar(".br", br), replaceSidecar(".gz", gz)]);
        }),
      );
      if (!cacheDir) return;
      const unused = (await readdir(cacheDir)).filter((name) => !cached.has(name));
      await Promise.all(unused.map((name) => rm(path.join(cacheDir, name), { force: true })));
    },
  };
}

const THEME_BOOT_SOURCE = "src/themeBoot.js";

/**
 * Loads src/themeBoot.js as a classic, render-blocking script at the top of
 * <head>, so <html> carries the cached theme before first paint.
 *
 * It cannot be an ordinary entry: Vite bundles only module scripts, and those
 * run after the document is parsed, by which time the shell may already have
 * painted. It cannot be inline either, because the server's CSP
 * (internal/server/frontend.go) allows scripts from 'self' only. So the build
 * emits it as a content-hashed /assets/ file, cached immutably like every
 * other asset, and the dev server serves the source file.
 */
function themeBootScript(): Plugin {
  let base = "/";
  let isBuild = false;
  let builtFileName: string | undefined;
  return {
    name: "theme-boot-script",
    configResolved(config) {
      base = config.base;
      isBuild = config.command === "build";
    },
    generateBundle: {
      // Must run before vite:build-html's generateBundle, which applies the
      // transformIndexHtml hook below, so the hashed name is known by then.
      order: "pre",
      async handler() {
        // Emitted assets skip the build's minifier, so minify it here: the
        // file sits on the render-blocking path and its source is half comment.
        const { code } = await transformWithEsbuild(
          readFileSync(path.resolve(__dirname, THEME_BOOT_SOURCE), "utf8"),
          THEME_BOOT_SOURCE,
          { minify: true },
        );
        const referenceId = this.emitFile({
          type: "asset",
          name: path.basename(THEME_BOOT_SOURCE),
          source: code,
        });
        builtFileName = this.getFileName(referenceId);
      },
    },
    transformIndexHtml: {
      order: "post",
      handler: () => {
        // The source path works only on the dev server. In a built shell it
        // falls through to the SPA fallback, which the browser refuses to run
        // as a script, so the cached theme would silently stop painting.
        if (isBuild && builtFileName === undefined) {
          throw new Error(
            "theme-boot-script: index.html was transformed before the boot script was emitted",
          );
        }
        return [
          {
            tag: "script",
            attrs: { src: base + (builtFileName ?? THEME_BOOT_SOURCE) },
            injectTo: "head-prepend",
          },
        ];
      },
    },
  };
}

/** Messages the admin area shows; src/i18n/catalog.ts loads them only when it asks. */
const ADMIN_MESSAGE_PREFIX = "web.admin.";
/**
 * Non-launch route namespaces split into `?part=extra` and loaded alongside
 * lazy routes so initial launch never downloads settings, collections, player,
 * watch-party, setup, reader, Live TV, or curator dialog strings up front.
 */
const EXTRA_MESSAGE_PREFIXES = [
  "web.settings.",
  "web.collections.",
  "web.watchTogether.",
  "watchParty.",
  "web.player.",
  "web.setup.",
  "web.subtitles.",
  "subtitleSearch.",
  "web.reader.",
  "web.markers.",
  "marker.",
  "web.recommendations.",
  "web.person.",
  "settingsManifest.",
  "upNext.",
  "bufferingQuality.",
  "introSkip.",
  "web.downloads.",
  "web.home.rows.",
  "web.home.addRow.",
  "web.item.episodeOrder.",
  "web.item.arrangeSeasons.",
  "web.item.editMetadata.",
  "web.item.split.",
  "web.item.translate.",
  "web.item.match.",
  "web.item.images.",
  "web.tv.",
  "tv.",
  "settings.liveBuffer.",
] as const;

/** Sub-prefixes inside EXTRA_MESSAGE_PREFIXES used directly by the eager launch shell. */
const EAGER_EXTRA_EXCEPTIONS = [
  "web.home.rows.kinds.tvOnNow",
  "web.settings.overlays.",
  "web.settings.notifications.push.error.",
  "web.settings.offlineChangeNotSaved",
  "web.settings.profiles.limitReached",
  "web.collections.builder.",
  "web.collections.guidedRules.",
  "web.collections.personalOwnership.",
  "web.collections.posterCard.",
  "web.player.bar.",
  "web.player.episode.",
  "web.player.error.",
  "web.player.watch.",
  // Home and search expose party actions before the room route loads.
  "watchParty.soloGuard.confirm",
  "web.player.room.leave",
  "web.watchTogether.actions.genericFailed",
  "web.watchTogether.candidate.stageForRoom",
  "web.watchTogether.common.suggestFailed",
  "web.watchTogether.detail.openRoom",
  "web.watchTogether.detail.playFailed",
  "web.watchTogether.detail.suggestedTo",
  "web.watchTogether.hub.codeLabel",
  "web.watchTogether.playing.guestNote",
  "web.watchTogether.playing.hostNote",
  "web.watchTogether.room.hostFooter",
  "web.watchTogether.voting.playForEveryone",
  // The sidebar's entry.
  "web.tv.title",
] as const;

export type CatalogPart = "app" | "extra" | "admin";

// Exported for vite.config.test.ts.
export function catalogPartForKey(key: string): CatalogPart {
  if (key.startsWith(ADMIN_MESSAGE_PREFIX)) return "admin";
  if (EAGER_EXTRA_EXCEPTIONS.some((prefix) => key === prefix || key.startsWith(prefix))) {
    return "app";
  }
  if (EXTRA_MESSAGE_PREFIXES.some((prefix) => key.startsWith(prefix))) return "extra";
  return "app";
}

const CATALOG_PART = /[\\/]src[\\/]locales[\\/][^\\/]+\.json\?part=(app|extra|admin)$/;

/**
 * Serves one part of a generated catalog: `locales/<tag>.json?part=admin` holds
 * the `web.admin.*` messages, `?part=extra` holds lazy-route namespaces, and
 * `?part=app` holds the core launch shell messages, so admin and lazy-route
 * text never ride in the launch bundle. Each part is still JSON, so Vite's JSON
 * plugin turns it into a module as it does the whole file.
 */
// Exported for vite.config.test.ts.
export function catalogParts(): Plugin {
  // ?part=app, ?part=extra and ?part=admin read the same locale JSON file
  // (~3 MB each). Cache the split strings per (file, mtimeMs) so builds and
  // test workers parse each catalog once instead of three times per load.
  const cache = new Map<
    string,
    Promise<{ mtimeMs: number; app: string; extra: string; admin: string }>
  >();

  function splitCatalog(file: string, mtimeMs: number) {
    return readFile(file, "utf8").then((raw) => {
      const messages = JSON.parse(raw) as Record<string, unknown>;
      const app: Record<string, unknown> = {};
      const extra: Record<string, unknown> = {};
      const admin: Record<string, unknown> = {};
      for (const [key, value] of Object.entries(messages)) {
        const part = catalogPartForKey(key);
        if (part === "admin") {
          admin[key] = value;
        } else if (part === "extra") {
          extra[key] = value;
        } else {
          app[key] = value;
        }
      }
      return {
        mtimeMs,
        app: JSON.stringify(app),
        extra: JSON.stringify(extra),
        admin: JSON.stringify(admin),
      };
    });
  }

  return {
    name: "silo-catalog-parts",
    enforce: "pre",
    async load(id) {
      const match = CATALOG_PART.exec(id);
      if (!match) return null;
      const file = id.slice(0, id.indexOf("?"));
      this.addWatchFile(file);
      const { mtimeMs } = await stat(file);
      const existing = cache.get(file);
      let entry = existing ? await existing : undefined;
      if (!entry || entry.mtimeMs !== mtimeMs) {
        const next = splitCatalog(file, mtimeMs);
        cache.set(file, next);
        try {
          entry = await next;
        } catch (err) {
          cache.delete(file);
          throw err;
        }
      }
      return entry[match[1] as CatalogPart];
    },
  };
}

const EN_CATALOG = path.resolve(__dirname, "src/locales/en.json");
// A quoted message id, or the static start of a computed one: a template
// literal's head (`web.x.${…}`, `web${…}`), a quoted prefix ending in "."
// ("web.x." + …), or any quoted operand of a following `+` ("web.x" + …).
const MESSAGE_ID_IN_CODE = /["'`]([A-Za-z][\w-]*(?:\.[\w-]*)*)(\$\{|["'`](\s*\+)?)/g;

/**
 * Static starts of computed ids that launch code may build although some
 * `?part=extra` id also begins with them, as they appear in the minified
 * bundle. Each entry says why its text never needs the extra part (it is
 * formatted only after `ensureExtraMessages()`, or shown through `serverText`,
 * which falls back to the server's English). Prefer literal ids, or a map of
 * them, over adding one.
 */
const LAUNCH_COMPUTED_ID_ALLOWLIST: readonly string[] = [];

/**
 * The `?part=extra` message ids `code` may name: quoted ids in that part, and
 * computed ids whose static start also begins one of them, shown as
 * `<start>${…}`. A computed id resolves only when every id it can produce is
 * outside that part; `allowed` lists starts to accept anyway. `keys` is every
 * id in the catalog. A start with no "." counts when it is a whole first
 * segment of such an id (`web${…}`). An id built with no literal start
 * (`${ns}.title`), or from part of a first segment (`we${…}`), is not seen, so
 * launch code names its ids literally.
 */
// Exported for vite.config.test.ts.
export function extraMessageIdsIn(
  code: string,
  keys: Iterable<string>,
  allowed: readonly string[] = LAUNCH_COMPUTED_ID_ALLOWLIST,
): string[] {
  const extra = [...keys].filter((key) => catalogPartForKey(key) === "extra");
  const extraIds = new Set(extra);
  const extraFirstSegments = new Set(extra.map((key) => key.split(".", 1)[0]));
  const found = new Set<string>();
  for (const [, id = "", end, plus] of code.matchAll(MESSAGE_ID_IN_CODE)) {
    if (end !== "${" && plus === undefined && !id.endsWith(".")) {
      if (extraIds.has(id)) found.add(id);
      continue;
    }
    if (allowed.includes(id)) continue;
    const reachesExtra = id.includes(".")
      ? extra.some((key) => key.startsWith(id))
      : extraFirstSegments.has(id);
    if (reachesExtra) found.add(`${id}\${…}`);
  }
  return [...found].sort();
}

/**
 * Fails the build when the launch bundle (the entry chunk and the chunks it
 * imports statically) names a `?part=extra` message, or computes an id that
 * could be one (`extraMessageIdsIn`). Only lazy routes and dialogs wait for
 * that part (`lazyWithExtraMessages`), so its text would render empty on the
 * first screen.
 */
function extraTextOutOfLaunchBundle(): Plugin {
  return {
    name: "extra-text-out-of-launch-bundle",
    apply: "build",
    async generateBundle(_options, bundle) {
      const chunks = new Map(
        Object.values(bundle).flatMap((output) =>
          output.type === "chunk" ? [[output.fileName, output] as const] : [],
        ),
      );
      const launch = new Set<string>();
      const visit = (fileName: string) => {
        const chunk = chunks.get(fileName);
        if (!chunk || launch.has(fileName)) return;
        launch.add(fileName);
        chunk.imports.forEach(visit);
      };
      for (const chunk of chunks.values()) if (chunk.isEntry) visit(chunk.fileName);
      const code = [...launch].map((fileName) => chunks.get(fileName)!.code).join("\n");
      const keys = Object.keys(JSON.parse(await readFile(EN_CATALOG, "utf8")) as object);
      const found = extraMessageIdsIn(code, keys);
      if (found.length > 0) {
        this.error(
          `The launch bundle uses ?part=extra messages, which render empty there: ${found.join(", ")}. ` +
            "Add their namespace to EAGER_EXTRA_EXCEPTIONS, show them from a lazy chunk, or name " +
            "computed ids literally (LAUNCH_COMPUTED_ID_ALLOWLIST lists the exceptions).",
        );
      }
    },
  };
}

// The server embeds dist and serves every file in it, and nothing in the app
// reads the Vite manifest. Only scripts/check-bundle-budget.mjs does, so the
// manifest moves next to dist instead of shipping.
const VITE_MANIFEST = ".vite/manifest.json";
const BUNDLE_MANIFEST_PATH = path.resolve(__dirname, ".bundle-manifest.json");

function moveManifestOutOfDist(): Plugin {
  return {
    name: "move-manifest-out-of-dist",
    apply: "build",
    writeBundle(options) {
      if (!options.dir) return;
      const manifestPath = path.resolve(options.dir, VITE_MANIFEST);
      if (!existsSync(manifestPath)) return;
      renameSync(manifestPath, BUNDLE_MANIFEST_PATH);
      const manifestDir = path.dirname(manifestPath);
      if (readdirSync(manifestDir).length === 0) rmdirSync(manifestDir);
    },
  };
}

export default defineConfig(({ mode }) => {
  const env = loadEnv(mode, process.cwd(), "");
  const apiProxyTarget = env.VITE_API_PROXY_TARGET || "http://localhost:8090";
  const hmrClientPort = Number(env.VITE_HMR_CLIENT_PORT || "");
  // Vite only lets bare IPv4 hosts through unlisted, so a dev server reached by
  // name — the local mDNS name, or a Tailscale MagicDNS name when someone views
  // the dev UI from another device on the tailnet — has to be allowed here.
  // VITE_ALLOWED_HOSTS adds any others (comma-separated).
  const allowedHosts = [
    "silo.local",
    ".ts.net",
    os.hostname(),
    ...(env.VITE_ALLOWED_HOSTS || "")
      .split(",")
      .map((host) => host.trim())
      .filter(Boolean),
  ];
  // Remote backends (e.g. the hosted dev server) sit behind vhost-routing
  // proxies that reject a localhost Host header; local backends don't care
  // either way but keeping Host intact preserves existing behavior.
  const apiProxyIsLocal = /^https?:\/\/(localhost|127\.0\.0\.1|\[?::1\]?)(:|\/|$)/.test(
    apiProxyTarget,
  );

  const webVersion = (
    JSON.parse(readFileSync(path.resolve(__dirname, "package.json"), "utf8")) as { version: string }
  ).version;
  // The Web job verifies compilation and bundle budget without shipping
  // dist/, so it sets SILO_SKIP_PRECOMPRESS=1 to skip writing .br/.gz sidecars.
  const skipPrecompress = env.SILO_SKIP_PRECOMPRESS === "1";

  return {
    plugins: [
      playerLicenses(__dirname),
      catalogParts(),
      extraTextOutOfLaunchBundle(),
      react(),
      tailwindcss(),
      themeBootScript(),
      ...(skipPrecompress ? [] : [precompressStaticAssets(env.SILO_PRECOMPRESS_CACHE)]),
      moveManifestOutOfDist(),
    ],
    json: {
      // With named exports on, Vite turns every top-level key of a JSON file
      // into JavaScript source, so each precompiled message in src/locales
      // (about 30 MB) becomes object and array AST nodes that Rollup keeps for
      // the whole build. That alone roughly doubles the heap `vite build`
      // needs. Off, any file over 10 kB becomes one `JSON.parse("...")` string,
      // which also parses faster in the browser. Nothing imports named exports
      // from JSON.
      namedExports: false,
    },
    define: {
      // Reported in X-Silo-Client-Version on every v2 request (src/api/v2/request.ts).
      __SILO_WEB_VERSION__: JSON.stringify(webVersion),
    },
    build: {
      // A font inlined into the CSS downloads for everyone, defeating the
      // unicode-range subsets in src/fonts.css, so fonts always stay files.
      assetsInlineLimit: (filePath: string) => (/\.woff2?$/.test(filePath) ? false : undefined),
      // scripts/check-bundle-budget.mjs reports the real brotli-11 launch cost,
      // and precompressStaticAssets writes gzip sidecars on release builds.
      reportCompressedSize: false,
      // scripts/check-bundle-budget.mjs reads the manifest to find the chunks
      // the entry loads before the app can run. moveManifestOutOfDist keeps it
      // out of the embedded bundle.
      manifest: VITE_MANIFEST,
      rollupOptions: {
        output: {
          manualChunks: vendorChunk,
        },
      },
    },
    worker: {
      format: "es",
      rollupOptions: {
        output: {
          banner: (chunk) =>
            chunk.moduleIds.some(
              (id) => id.includes("/mediabunny/") || id.includes("/engine/wasm/"),
            )
              ? "/*! Player licenses and corresponding source: /licenses/player.txt */"
              : "",
        },
      },
    },
    optimizeDeps: {
      // jassub spawns its own module worker with import.meta.url paths; the
      // dep optimizer rewrites those into .vite/deps where the worker file
      // doesn't exist, so the ASS renderer never initializes in dev.
      exclude: ["jassub"],
      // CJS deps of the excluded package still need prebundling for ESM interop.
      include: ["jassub > throughput", "jassub > rvfc-polyfill"],
    },
    resolve: {
      alias: [
        { find: "@", replacement: path.resolve(__dirname, "./src") },
        // Resolve pdf.min.mjs from pdfjs-dist's legacy build so Rollup bundles
        // it into a precompressed /assets/ chunk without shipping a duplicate
        // uncompressed copy under public/vendor/pdfjs/.
        {
          find: "@pdfjs",
          replacement: path.resolve(__dirname, "./node_modules/pdfjs-dist/legacy/build"),
        },
        // Catalog messages arrive precompiled (src/locales), so the ICU parser
        // never runs; its no-parser build keeps it out of the bundle.
        {
          find: /^@formatjs\/icu-messageformat-parser$/,
          replacement: "@formatjs/icu-messageformat-parser/no-parser.js",
        },
      ],
    },
    server: {
      host: "0.0.0.0",
      allowedHosts,
      hmr:
        Number.isFinite(hmrClientPort) && hmrClientPort > 0
          ? { clientPort: hmrClientPort }
          : undefined,
      proxy: {
        "/api": {
          target: apiProxyTarget,
          changeOrigin: !apiProxyIsLocal,
          secure: true,
          ws: true,
        },
      },
    },
    test: {
      environment: "jsdom",
      globals: true,
      setupFiles: ["./src/test-setup.ts"],
      // vmThreads workers are threads in one process, and vitest's default
      // recycle limit is total RAM divided by the worker count, so together
      // they may grow to nearly all of the machine's memory. Recycling each
      // worker at 512MB bounds that without lowering the worker count or
      // slowing the run; a lower limit recycles so often that it does slow.
      vmMemoryLimit: "512MB",
      projects: [
        {
          extends: true,
          test: { name: "threads", pool: "threads", include: THREADS_TESTS },
        },
        {
          extends: true,
          test: {
            name: "vmThreads",
            pool: "vmThreads",
            include: [...configDefaults.include, ...THREADS_TESTS.map((file) => `!${file}`)],
          },
        },
      ],
    },
  };
});
