// Reports the launch cost of a production build and checks the parts of it
// that a config change can break. Run it after `pnpm run build`.
//
// It prints the brotli-11 size of everything the browser must download before
// the app runs: the index.html entry chunk, its static-import closure, and
// their CSS, read from the Vite manifest that vite.config.ts moves out of dist
// to .bundle-manifest.json. Lazy chunks are excluded. The size is reported, not
// gated.
//
// It fails when the vendor chunk is missing or imports another chunk, since
// its URL then stops surviving releases, when the launch code is split over
// more files, a page needs too many files or chunks import each other in a
// circle, when dist/index.html loads a stylesheet or classic script from another
// origin that holds back first paint, when a built stylesheet has a rule whose
// blur only Safari draws, and when the eager CSS declares Tailwind's cascade
// layers out of order.
//
// Usage: node scripts/check-bundle-budget.mjs
import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { brotliCompressSync, constants } from "node:zlib";

const webRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const distDir = path.join(webRoot, "dist");
const manifestPath = path.join(webRoot, ".bundle-manifest.json");

const ENTRY = "index.html";

/**
 * Returns the output files the entry loads before it can run: its own chunk,
 * every chunk reachable through static imports, and the CSS those chunks
 * carry. Dynamic imports are lazy and stay out.
 */
function eagerFiles(manifest, entryKey = ENTRY) {
  if (!manifest[entryKey]) throw new Error(`manifest has no ${entryKey} entry`);
  const js = [];
  const css = new Set();
  const seen = new Set();
  const visit = (key) => {
    if (seen.has(key)) return;
    seen.add(key);
    const chunk = manifest[key];
    if (!chunk) throw new Error(`manifest references missing chunk ${key}`);
    js.push(chunk.file);
    for (const file of chunk.css ?? []) css.add(file);
    for (const imported of chunk.imports ?? []) visit(imported);
  };
  visit(entryKey);
  return { js, css: [...css] };
}

/** Name vite.config.ts gives the chunk that holds React and the router. */
export const VENDOR_CHUNK_NAME = "vendor-react";

/**
 * The vendor chunk keeps its URL across releases only while it imports no
 * other chunk: an import pulls the imported chunk's content hash into its own.
 * scripts/shared-chunks.ts puts the dependencies of the vendor packages into the
 * vendor chunk, so an import only appears after a config change splits vendor
 * code across chunks, such as a second manual chunk that claims a shared module.
 */
function vendorChunkFailures(manifest) {
  const vendor = Object.values(manifest).find((chunk) => chunk.name === VENDOR_CHUNK_NAME);
  if (!vendor) {
    return [
      `the manifest has no ${VENDOR_CHUNK_NAME} chunk. Check manualChunks in vite.config.ts.`,
    ];
  }
  if (!vendor.imports?.length) return [];
  return [
    `${vendor.file} imports ${vendor.imports.join(", ")}, so its hash changes with the app. ` +
      "Check manualChunks in vite.config.ts: another chunk now holds code the vendor chunk depends on.",
  ];
}

/** The most files one lazy import may load. Without shared chunks some need 79; with them, 25. */
const MAX_LAZY_FILES = 40;

/**
 * Checks what scripts/shared-chunks.ts is there for: the launch code stays in
 * the entry and vendor chunks, and no page waits for dozens of small files. A
 * circle of imports can run a module before the one it needs, which leaves a
 * blank page.
 */
function chunkLayoutFailures(manifest) {
  const failures = [];
  const launch = new Set(eagerFiles(manifest).js);
  if (launch.size !== 2) {
    failures.push(`the app needs ${launch.size} scripts to start: ${[...launch].join(", ")}`);
  }
  for (const [key, chunk] of Object.entries(manifest)) {
    if (!chunk.isDynamicEntry) continue;
    const files = eagerFiles(manifest, key).js.filter((file) => !launch.has(file));
    if (files.length > MAX_LAZY_FILES) failures.push(`${key} needs ${files.length} scripts`);
  }
  const done = new Set();
  const visit = (key, trail) => {
    if (trail.includes(key)) {
      failures.push(
        `chunks import each other: ${[...trail.slice(trail.indexOf(key)), key].join(" > ")}`,
      );
    } else if (!done.has(key)) {
      for (const imported of manifest[key].imports ?? []) visit(imported, [...trail, key]);
      done.add(key);
    }
  };
  for (const key of Object.keys(manifest)) visit(key, []);
  return failures.map((failure) => `${failure}. Check scripts/shared-chunks.ts.`);
}

const tagPattern = /<(link|script)\b([^>]*)>/gi;
const attributePattern = /([^\s=/]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?/g;

function parseAttributes(source) {
  const attributes = new Map();
  for (const match of source.matchAll(attributePattern)) {
    attributes.set(match[1].toLowerCase(), match[2] ?? match[3] ?? match[4] ?? "");
  }
  return attributes;
}

function isCrossOrigin(url) {
  return /^(?:[a-z][a-z0-9+.-]*:)?\/\//i.test(url.trim());
}

/**
 * Lists the cross-origin stylesheets and classic scripts in an HTML document
 * that block rendering. Module, async, and deferred scripts do not block, and
 * neither do print-only stylesheets or preconnect and preload hints.
 */
function crossOriginRenderBlocking(html) {
  const blocking = [];
  for (const [, tag, source] of html.matchAll(tagPattern)) {
    const attributes = parseAttributes(source);
    if (tag.toLowerCase() === "link") {
      const rel = (attributes.get("rel") ?? "").toLowerCase().split(/\s+/);
      const href = attributes.get("href") ?? "";
      const media = (attributes.get("media") ?? "").trim().toLowerCase();
      if (!rel.includes("stylesheet") || attributes.has("disabled") || media === "print") continue;
      if (isCrossOrigin(href)) blocking.push(href);
    } else {
      const src = attributes.get("src") ?? "";
      const type = (attributes.get("type") ?? "").trim().toLowerCase();
      if (type === "module" || attributes.has("async") || attributes.has("defer")) continue;
      if (isCrossOrigin(src)) blocking.push(src);
    }
  }
  return blocking;
}

/** Returns one message per cross-origin render-blocking resource. */
function renderBlockingFailures(blocking) {
  return blocking.map(
    (url) =>
      `index.html blocks first paint on ${url}. ` +
      "Self-host the resource or load it without blocking first paint.",
  );
}

/**
 * Lists the selectors of rules in a built stylesheet that set
 * -webkit-backdrop-filter without backdrop-filter. Chrome and Firefox read only
 * the unprefixed property, so they draw such a surface without blur. The build's
 * Lightning CSS pass produces these from `backdrop-filter: X;` followed by
 * `-webkit-backdrop-filter: X;`; see the glass section of src/app.css.
 */
function webkitOnlyBackdropRules(css) {
  const selectors = [];
  for (const [, selector, body] of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    const properties = new Set(
      body.split(";").map((declaration) => declaration.split(":")[0].trim().toLowerCase()),
    );
    if (properties.has("-webkit-backdrop-filter") && !properties.has("backdrop-filter")) {
      selectors.push(selector.trim());
    }
  }
  return selectors;
}

/** Tailwind's cascade layers, lowest priority first. */
const TAILWIND_LAYERS = ["theme", "base", "components", "utilities"];

/**
 * Returns one message when the layers of the eager stylesheets first appear in
 * another order than Tailwind's. The browser orders layers by first appearance,
 * and the build drops Tailwind's own order statement, so a stylesheet with
 * `@layer components` that precedes app.css makes Preflight (`base`) beat every
 * utility: all padding and margin utilities compute to 0.
 * `css` is the eager stylesheets joined in load order.
 */
function layerOrderFailures(css) {
  const first = new Map();
  for (const match of css.matchAll(/@layer\s+([^{};]+)[{;]/g)) {
    for (const name of match[1].split(",").map((part) => part.trim())) {
      if (TAILWIND_LAYERS.includes(name) && !first.has(name)) first.set(name, match.index);
    }
  }
  const seen = [...first].sort((a, b) => a[1] - b[1]).map(([name]) => name);
  const wanted = TAILWIND_LAYERS.filter((name) => first.has(name));
  if (seen.join() === wanted.join()) return [];
  return [
    `the eager CSS first declares the layers in the order ${seen.join(", ")}, not ${wanted.join(", ")}. ` +
      "A stylesheet with @layer blocks loads before app.css, so Preflight beats every utility. " +
      "Import app.css before any module that imports a layered stylesheet (main.tsx).",
  ];
}

function brotliSize(bytes) {
  return brotliCompressSync(bytes, {
    params: { [constants.BROTLI_PARAM_QUALITY]: 11 },
  }).byteLength;
}

function measure() {
  if (!existsSync(manifestPath)) {
    throw new Error(
      `${path.relative(webRoot, manifestPath)} is missing. Run \`pnpm run build\` first.`,
    );
  }
  const manifest = JSON.parse(readFileSync(manifestPath, "utf8"));
  const { js, css } = eagerFiles(manifest);
  const files = [...js, ...css].map((file) => {
    const bytes = readFileSync(path.join(distDir, file));
    return { file, raw: bytes.byteLength, brotli: brotliSize(bytes) };
  });
  const html = readFileSync(path.join(distDir, "index.html"), "utf8");
  const blocking = crossOriginRenderBlocking(html);
  const stylesheets = new Set(Object.values(manifest).flatMap((chunk) => chunk.css ?? []));
  const backdropFailures = [...stylesheets].flatMap((file) =>
    webkitOnlyBackdropRules(readFileSync(path.join(distDir, file), "utf8")).map(
      (selector) =>
        `${file}: ${selector} sets -webkit-backdrop-filter without backdrop-filter, ` +
        "so Chrome and Firefox draw it without blur. " +
        "Declare backdrop-filter after -webkit-backdrop-filter in the source.",
    ),
  );
  const eagerCss = css.map((file) => readFileSync(path.join(distDir, file), "utf8")).join("\n");
  return {
    files,
    blocking,
    chunkCount: Object.values(manifest).filter((chunk) => chunk.file.endsWith(".js")).length,
    vendorFailures: vendorChunkFailures(manifest),
    layoutFailures: chunkLayoutFailures(manifest),
    backdropFailures,
    layerFailures: layerOrderFailures(eagerCss),
  };
}

function main(argv) {
  if (argv.length > 0) throw new Error(`unknown argument: ${argv.join(" ")}`);

  const {
    files,
    blocking,
    chunkCount,
    vendorFailures,
    layoutFailures,
    backdropFailures,
    layerFailures,
  } = measure();
  for (const { file, raw, brotli } of files) {
    console.log(`  ${file}  ${raw} B raw, ${brotli} B brotli`);
  }
  const eagerBrotliBytes = files.reduce((total, file) => total + file.brotli, 0);
  console.log(
    `eager launch bundle: ${eagerBrotliBytes} B brotli in ${files.length} files; ` +
      `${chunkCount} JS chunks in the manifest`,
  );

  const failures = [
    ...vendorFailures,
    ...layoutFailures,
    ...renderBlockingFailures(blocking),
    ...backdropFailures,
    ...layerFailures,
  ];
  for (const failure of failures) console.error(`bundle check: ${failure}`);
  if (failures.length === 0) console.log("bundle check: passed");
  return failures.length === 0 ? 0 : 1;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.exitCode = main(process.argv.slice(2));
}
