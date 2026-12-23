import notoSansArabicUrl from "@fontsource/noto-sans-arabic/files/noto-sans-arabic-arabic-400-normal.woff2?url";
import notoSansArabicLatinExtUrl from "@fontsource/noto-sans-arabic/files/noto-sans-arabic-latin-ext-400-normal.woff2?url";
import notoSansArabicLatinUrl from "@fontsource/noto-sans-arabic/files/noto-sans-arabic-latin-400-normal.woff2?url";
import notoSansJPUrl from "@fontsource/noto-sans-jp/files/noto-sans-jp-japanese-400-normal.woff2?url";
import notoSansKRUrl from "@fontsource/noto-sans-kr/files/noto-sans-kr-korean-400-normal.woff2?url";
import notoSansSCUrl from "@fontsource/noto-sans-sc/files/noto-sans-sc-chinese-simplified-400-normal.woff2?url";
import notoSansTCUrl from "@fontsource/noto-sans-tc/files/noto-sans-tc-chinese-traditional-400-normal.woff2?url";
import notoSansThaiLatinExtUrl from "@fontsource/noto-sans-thai/files/noto-sans-thai-latin-ext-400-normal.woff2?url";
import notoSansThaiLatinUrl from "@fontsource/noto-sans-thai/files/noto-sans-thai-latin-400-normal.woff2?url";
import notoSansThaiUrl from "@fontsource/noto-sans-thai/files/noto-sans-thai-thai-400-normal.woff2?url";

/**
 * A fallback font for a writing system that JASSUB's built-in default
 * (Liberation Sans, Latin-only) cannot render.
 *
 * JASSUB/libass renders missing glyphs with its `defaultFont` — the font used
 * whenever a subtitle style's named font is absent OR lacks glyphs for the text
 * being drawn. This libass build does NOT search other loaded fonts for glyph
 * coverage, so merely adding a font (via `fonts`/`availableFonts`) does nothing
 * unless a style names it; the font has to be the `defaultFont`. Several files
 * of that one family do work: libass takes each glyph from a face that has it.
 * A single font can't cover every script, so we pick the default per
 * track/script.
 */
export interface SubtitleFallbackFont {
  /** Font family key, lower-cased to match JASSUB's case-insensitive lookup. */
  family: string;
  /** Font file URLs preloaded into JASSUB for this family. */
  urls: string[];
  /** Further files of the family, loaded for the characters a track uses. */
  slices?: FontSlices;
}

/**
 * Fontsource's slices of a font: many small files of the same family, each
 * covering the Unicode ranges its unicode.json lists under the slice's key.
 */
interface FontSlices {
  /** Characters the font's `urls` already cover; others come from slices. */
  covered: RegExp;
  /** Slice key ("[87]") -> file URL. */
  urls: Record<string, string>;
  /** Lazily loads unicode.json: slice key -> "U+266a,U+3000-303f,...". */
  ranges: () => Promise<unknown>;
}

const NOTO_SANS_ARABIC: SubtitleFallbackFont = {
  family: "noto sans arabic",
  urls: [notoSansArabicUrl, notoSansArabicLatinUrl, notoSansArabicLatinExtUrl],
};

const NOTO_SANS_THAI: SubtitleFallbackFont = {
  family: "noto sans thai",
  urls: [notoSansThaiUrl, notoSansThaiLatinUrl, notoSansThaiLatinExtUrl],
};

// Every Fontsource file of the CJK fonts: the numbered slices, the named
// Latin, Cyrillic and Vietnamese subsets, and the regional subsets imported
// above (unicode.json has no entry for those, so they are never picked as a
// slice). All are built as assets; a track fetches only the few it needs.
const CJK_SLICE_FILES = import.meta.glob<string>(
  "/node_modules/@fontsource/noto-sans-{sc,tc,jp,kr}/files/noto-sans-*-400-normal.woff2",
  { query: "?url", import: "default", eager: true },
);
const CJK_UNICODE_RANGES = import.meta.glob(
  "/node_modules/@fontsource/noto-sans-{sc,tc,jp,kr}/unicode.json",
  { import: "default" },
);

/**
 * The slices of Fontsource's noto-sans-<name>, keyed as its unicode.json keys
 * them ("[87]", "cyrillic"). The regional subset has no unicode.json entry, so
 * it is never picked as a slice.
 */
function cjkSlices(name: "sc" | "tc" | "jp" | "kr", covered: RegExp): FontSlices {
  const packagePath = `/node_modules/@fontsource/noto-sans-${name}/`;
  const urls: Record<string, string> = {};
  for (const [path, url] of Object.entries(CJK_SLICE_FILES)) {
    const key = path.startsWith(packagePath)
      ? new RegExp(`/noto-sans-${name}-(.+)-400-normal\\.woff2$`).exec(path)?.[1]
      : undefined;
    if (key) urls[/^\d+$/.test(key) ? `[${key}]` : key] = url;
  }
  const loadRanges = CJK_UNICODE_RANGES[`${packagePath}unicode.json`];
  return { covered, urls, ranges: () => (loadRanges ? loadRanges() : Promise.resolve({})) };
}

const HAN_BLOCKS = String.raw`\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff`;
const KANA_BLOCKS = String.raw`\u3040-\u30ff\u31f0-\u31ff`;
const HANGUL_BLOCKS = String.raw`\u1100-\u11ff\u3130-\u318f\uac00-\ud7af`;
const HAN = new RegExp(`[${HAN_BLOCKS}]`);

// The CJK fonts are Fontsource's single-file regional subsets (about 0.5 to
// 1.1 MB each, Latin included), fetched only for a track that needs one. They
// cover the common characters of their script, but not the symbols,
// punctuation and other scripts subtitles also use (♪, ～, fullwidth ！ in
// Traditional Chinese and Korean, Cyrillic), which come from the small slices
// covering each one the track uses. Han characters outside a subset (some
// Cantonese characters, for one) still render as boxes: telling which ones are
// outside would take the subset's character map. The SC, TC and JP files have
// no Greek, so Greek in a track that gets one of them boxes too. The name table calls each
// family "Noto Sans SC Thin" and so on although the glyphs are the 400 weight,
// and libass matches defaultFont against that name.
const NOTO_SANS_SC: SubtitleFallbackFont = {
  family: "noto sans sc thin",
  urls: [notoSansSCUrl],
  slices: cjkSlices("sc", HAN),
};

const NOTO_SANS_TC: SubtitleFallbackFont = {
  family: "noto sans tc thin",
  urls: [notoSansTCUrl],
  slices: cjkSlices("tc", HAN),
};

const NOTO_SANS_JP: SubtitleFallbackFont = {
  family: "noto sans jp thin",
  urls: [notoSansJPUrl],
  slices: cjkSlices("jp", new RegExp(`[${HAN_BLOCKS}${KANA_BLOCKS}]`)),
};

// The Korean subset has no Han, so Hanja come from the slices too.
const NOTO_SANS_KR: SubtitleFallbackFont = {
  family: "noto sans kr thin",
  urls: [notoSansKRUrl],
  slices: cjkSlices("kr", new RegExp(`[${HANGUL_BLOCKS}]`)),
};

// Primary ISO-639 language subtag (2- and 3-letter forms) -> fallback font
// whose script the Latin default cannot render. Chinese is resolved separately
// because its script variant decides between the Simplified and Traditional
// fonts.
const FALLBACK_BY_LANGUAGE: Record<string, SubtitleFallbackFont> = {
  ar: NOTO_SANS_ARABIC,
  ara: NOTO_SANS_ARABIC,
  th: NOTO_SANS_THAI,
  tha: NOTO_SANS_THAI,
  ja: NOTO_SANS_JP,
  jpn: NOTO_SANS_JP,
  ko: NOTO_SANS_KR,
  kor: NOTO_SANS_KR,
};

const CHINESE_LANGUAGES = new Set(["zh", "chi", "zho", "cmn", "yue"]);
// A script subtag names the variant outright; a region only implies one, so it
// decides only when no script subtag is given ("zh-Hans-HK" is Simplified).
const TRADITIONAL_REGIONS = new Set(["tw", "hk", "mo"]);
const SIMPLIFIED_REGIONS = new Set(["cn", "sg"]);

const FALLBACK_BY_SCRIPT: Array<{ pattern: RegExp; font: SubtitleFallbackFont }> = [
  // Arabic, Arabic Supplement, Arabic Extended-A, Arabic Presentation Forms.
  {
    pattern: /[\u0600-\u06ff\u0750-\u077f\u08a0-\u08ff\ufb50-\ufdff\ufe70-\ufeff]/,
    font: NOTO_SANS_ARABIC,
  },
  { pattern: /[\u0e00-\u0e7f]/, font: NOTO_SANS_THAI },
];

const HANGUL_CHARS = new RegExp(`[${HANGUL_BLOCKS}]`, "g");
// Kana letters only: Korean text uses the katakana middle dot (・) too.
const HAN_OR_KANA_CHARS = new RegExp(
  `[${HAN_BLOCKS}\\u3041-\\u3096\\u30a1-\\u30fa\\u31f0-\\u31ff]`,
  "g",
);

/**
 * The text libass draws: each Dialogue line's Text field with its override
 * blocks removed. Styles, the script title and Comment lines often name CJK
 * fonts or credit a fansub group in Chinese; reading them would give an
 * English or Polish track a CJK default font that lacks its letters.
 */
function dialogueText(subtitleContent: string): string {
  let fieldCount = 10;
  let inEvents = false;
  const lines: string[] = [];
  // libass also ends a line at a bare CR, as old Mac tools wrote them.
  for (const rawLine of subtitleContent.split(/\r\n|\r|\n/)) {
    const line = rawLine.trimStart();
    if (line.startsWith("[")) {
      inEvents = line.toLowerCase().startsWith("[events]");
      continue;
    }
    if (!inEvents) continue;
    const colon = line.indexOf(":");
    if (colon < 0) continue;
    const kind = line.slice(0, colon).toLowerCase();
    const value = line.slice(colon + 1);
    if (kind === "format") {
      fieldCount = value.split(",").length;
    } else if (kind === "dialogue") {
      // Text is the last field, and the only one that may contain commas.
      let text = value;
      for (let i = 1; i < fieldCount; i += 1) {
        const comma = text.indexOf(",");
        if (comma < 0) {
          text = "";
          break;
        }
        text = text.slice(comma + 1);
      }
      lines.push(text.replace(/\{[^}]*\}/g, ""));
    }
  }
  return lines.join("\n");
}

// Hiragana and Katakana letters. The middle dot and long vowel mark (U+30FB,
// U+30FC) are left out: Chinese text uses them too.
const KANA_LETTERS = /[\u3041-\u3096\u30a1-\u30fa\u31f0-\u31ff]/;

// Common Chinese characters Japanese does not use, in both scripts (not 兒 or
// 關, which old Japanese names keep).
const CHINESE_ONLY = /[你她们这说么吗还让别們說嗎讓從點樣麼]/;

// Common characters written differently in Traditional and Simplified Chinese,
// used to pick the font for Chinese text whose tag names no script variant
// ("zh", "chi"), as embedded tracks usually are.
const TRADITIONAL_MARKERS = /[們這個說時來為會對嗎沒還過讓從見現話點謝樣開問關長頭東兒]/g;
const SIMPLIFIED_MARKERS = /[们这个说时来为会对吗没还过让从见现话点谢样开问关长头东儿]/g;

function countMatches(text: string, pattern: RegExp): number {
  return text.match(pattern)?.length ?? 0;
}

function chineseFontForText(subtitleContent: string): SubtitleFallbackFont {
  const traditional = countMatches(subtitleContent, TRADITIONAL_MARKERS);
  const simplified = countMatches(subtitleContent, SIMPLIFIED_MARKERS);
  return traditional > simplified ? NOTO_SANS_TC : NOTO_SANS_SC;
}

/**
 * Japanese or Chinese, for untagged text with kana or Han. Text with kana is
 * Japanese unless it also has characters only Chinese uses: then it is Chinese
 * with a little Japanese (の for 的, song lyrics, a bilingual track), and the
 * Chinese fonts carry kana while the Japanese one lacks many Chinese forms.
 */
function hanOrKanaFontForText(subtitleContent: string): SubtitleFallbackFont | null {
  if (KANA_LETTERS.test(subtitleContent) && !CHINESE_ONLY.test(subtitleContent)) {
    return NOTO_SANS_JP;
  }
  return HAN.test(subtitleContent) ? chineseFontForText(subtitleContent) : null;
}

/**
 * Returns the font to use as JASSUB's `defaultFont` for a subtitle track: by
 * its language tag first, then by the scripts in its dialogue. Null keeps
 * JASSUB's built-in Latin default.
 */
export function fallbackFontForSubtitle(
  language: string | undefined,
  subtitleContent: string,
): SubtitleFallbackFont | null {
  const [primary = "", ...subtags] = (language ?? "").toLowerCase().split(/[-_]/);
  const languageFont = FALLBACK_BY_LANGUAGE[primary];
  if (languageFont) return languageFont;
  if (CHINESE_LANGUAGES.has(primary)) {
    if (subtags.includes("hant")) return NOTO_SANS_TC;
    if (subtags.includes("hans")) return NOTO_SANS_SC;
    if (subtags.some((subtag) => TRADITIONAL_REGIONS.has(subtag))) return NOTO_SANS_TC;
    if (subtags.some((subtag) => SIMPLIFIED_REGIONS.has(subtag))) return NOTO_SANS_SC;
    return chineseFontForText(dialogueText(subtitleContent));
  }

  const text = dialogueText(subtitleContent);
  const scriptFont = FALLBACK_BY_SCRIPT.find(({ pattern }) => pattern.test(text));
  if (scriptFont) return scriptFont.font;
  // A Chinese or Japanese track with a Korean sign or song line keeps its own
  // font: with the Korean one, every Han character would come from a slice.
  const hangul = countMatches(text, HANGUL_CHARS);
  if (hangul > 0 && hangul >= countMatches(text, HAN_OR_KANA_CHARS)) return NOTO_SANS_KR;
  return hanOrKanaFontForText(text);
}

type CodePointRange = [number, number];

const parsedSliceRanges = new WeakMap<FontSlices, Promise<Array<[string, CodePointRange[]]>>>();

/** Parses unicode.json's "U+266a,U+3000-303f" values into code point ranges. */
function sliceRanges(slices: FontSlices): Promise<Array<[string, CodePointRange[]]>> {
  let parsed = parsedSliceRanges.get(slices);
  if (!parsed) {
    parsed = slices.ranges().then((json) =>
      Object.entries(json as Record<string, string>)
        .filter(([key]) => key in slices.urls)
        .map(([key, value]): [string, CodePointRange[]] => [
          key,
          value.split(",").map((range) => {
            const [start = "", end = start] = range.trim().replace(/^U\+/i, "").split("-");
            return [parseInt(start, 16), parseInt(end, 16)];
          }),
        ]),
    );
    parsed.catch(() => parsedSliceRanges.delete(slices));
    parsedSliceRanges.set(slices, parsed);
  }
  return parsed;
}

/**
 * Returns the URLs of the font's files that cover the subtitle's characters:
 * its own files, plus the slice holding each character outside them that the
 * track draws. ASCII is in every file.
 */
export async function fallbackFontUrlsForSubtitle(
  font: SubtitleFallbackFont,
  subtitleContent: string,
): Promise<string[]> {
  const { slices } = font;
  if (!slices) return font.urls;
  const codePoints = new Set<number>();
  for (const char of new Set(dialogueText(subtitleContent))) {
    const codePoint = char.codePointAt(0) ?? 0;
    if (codePoint >= 0x80 && !slices.covered.test(char)) codePoints.add(codePoint);
  }
  if (codePoints.size === 0) return font.urls;

  const keys = new Set<string>();
  const ranges = await sliceRanges(slices);
  for (const codePoint of codePoints) {
    const match = ranges.find(([, list]) =>
      list.some(([start, end]) => codePoint >= start && codePoint <= end),
    );
    if (match) keys.add(match[0]);
  }
  return [...font.urls, ...[...keys].map((key) => slices.urls[key]!)];
}

const fontFileCache = new Map<string, Promise<Uint8Array>>();
const MAX_FONT_BUNDLE_CACHE_ENTRIES = 4;
const MAX_FONT_BUNDLE_CACHE_BYTES = 64 * 1024 * 1024;

interface FontBundleCacheEntry {
  promise: Promise<Uint8Array[]>;
  bytes: number;
  /** The signal of the request still filling this entry, if any. */
  signal?: AbortSignal;
}

const fontBundleCache = new Map<string, FontBundleCacheEntry>();

interface SubtitleFontBundleItem {
  name: string;
  data: string;
}

/** How long the renderer waits for slices once the font's own files load. */
export const OPTIONAL_SLICE_WAIT_MS = 5_000;

/**
 * Loads the font's files that cover the subtitle's characters. The font's own
 * files are required; a slice that fails to load, or is still loading
 * OPTIONAL_SLICE_WAIT_MS after them, only costs its characters. Waiting on a
 * stalled slice would let the hook's stall timer fail the whole track, and
 * its retries would wait on the same cached request.
 */
export async function loadSubtitleFallbackFontData(
  font: SubtitleFallbackFont,
  subtitleContent: string,
): Promise<Uint8Array[]> {
  const loaded: Uint8Array[] = [];
  const pending = new Map<string, Promise<Uint8Array>>();
  const slices = fallbackFontUrlsForSubtitle(font, subtitleContent)
    .then((urls) =>
      Promise.allSettled(
        urls.slice(font.urls.length).map((url) => {
          const request = loadFontFile(url);
          pending.set(url, request);
          return request.then((data) => loaded.push(data)).finally(() => pending.delete(url));
        }),
      ),
    )
    .catch(() => undefined);
  const base = await Promise.all(font.urls.map(loadFontFile));
  let timer: ReturnType<typeof setTimeout> | undefined;
  const expired = new Promise<void>((resolve) => {
    timer = setTimeout(resolve, OPTIONAL_SLICE_WAIT_MS);
  });
  await Promise.race([slices, expired]).finally(() => clearTimeout(timer));
  // A slice still loading is dropped from the cache, so the next load of a
  // track asks again instead of waiting on a request that may never answer.
  for (const [url, request] of pending) {
    if (fontFileCache.get(url) === request) fontFileCache.delete(url);
  }
  return [...base, ...loaded];
}

function loadFontFile(url: string): Promise<Uint8Array> {
  const cached = fontFileCache.get(url);
  if (cached) return cached;

  const promise = fetch(url)
    .then(async (response) => {
      if (!response.ok) {
        throw new Error(`HTTP ${response.status}`);
      }
      return new Uint8Array(await response.arrayBuffer());
    })
    .catch((err) => {
      fontFileCache.delete(url);
      throw err;
    });
  fontFileCache.set(url, promise);
  return promise;
}

export function loadSubtitleFontBundle(url: string, signal?: AbortSignal): Promise<Uint8Array[]> {
  const cached = fontBundleCache.get(url);
  // A request aborted by an effect cleanup stays cached until its rejection
  // settles; the effect that replaces it must not reuse it.
  if (cached && !cached.signal?.aborted) {
    fontBundleCache.delete(url);
    fontBundleCache.set(url, cached);
    return cached.promise;
  }

  const entry: FontBundleCacheEntry = {
    promise: Promise.resolve([]),
    bytes: 0,
    signal,
  };
  const promise = fetch(url, { signal })
    .then(async (response) => {
      if (!response.ok) {
        throw new Error(`HTTP ${response.status}`);
      }
      return (await response.json()) as { items: SubtitleFontBundleItem[] };
    })
    .then(({ items }) => items.map((item) => base64ToBytes(item.data)))
    .then((fonts) => {
      entry.signal = undefined;
      entry.bytes = totalByteLength(fonts);
      if (entry.bytes > MAX_FONT_BUNDLE_CACHE_BYTES) {
        deleteFontBundleEntry(url, entry);
      } else {
        evictFontBundleCache();
      }
      return fonts;
    });

  // Do not poison the cache with transient network errors or aborted requests.
  const cachedPromise = promise.catch((err) => {
    deleteFontBundleEntry(url, entry);
    throw err;
  });
  entry.promise = cachedPromise;
  fontBundleCache.set(url, entry);
  evictFontBundleCache();
  return cachedPromise;
}

function deleteFontBundleEntry(url: string, entry: FontBundleCacheEntry): void {
  if (fontBundleCache.get(url) === entry) fontBundleCache.delete(url);
}

function totalByteLength(chunks: Uint8Array[]): number {
  return chunks.reduce((total, chunk) => total + chunk.byteLength, 0);
}

function evictFontBundleCache(): void {
  while (fontBundleCache.size > MAX_FONT_BUNDLE_CACHE_ENTRIES) {
    const oldest = fontBundleCache.keys().next().value;
    if (!oldest) return;
    fontBundleCache.delete(oldest);
  }

  let total = 0;
  for (const entry of fontBundleCache.values()) {
    total += entry.bytes;
  }

  while (total > MAX_FONT_BUNDLE_CACHE_BYTES) {
    const oldest = fontBundleCache.entries().next().value;
    if (!oldest) return;
    const [url, entry] = oldest;
    fontBundleCache.delete(url);
    total -= entry.bytes;
  }
}

function base64ToBytes(value: string): Uint8Array {
  const binary = atob(value);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i += 1) {
    bytes[i] = binary.charCodeAt(i);
  }
  return bytes;
}
