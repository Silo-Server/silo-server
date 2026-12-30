import { SOURCE_LOGO_PATH } from "./imagePaths";

/**
 * Whether the server itself serves a live channel's logo, as its source names
 * it. Such a URL takes the size the client draws it at, and may answer 503 the
 * first time while the server fetches the logo.
 */
export function isSourceLogo(url: string): boolean {
  return url.includes(SOURCE_LOGO_PATH);
}

/**
 * The one size every tile asks a source logo for, in device pixels. The
 * largest tile draws its logo about 61 CSS pixels wide inside its padding,
 * 122 device pixels on a 2x screen, so 128 is sharp everywhere that matters,
 * and every tile of a channel on the page (a card's large and small tile,
 * the guide row, the player) shares one request and one cached image.
 */
const SOURCE_LOGO_PIXELS = 128;

/**
 * The URL to draw a logo from: a source logo at SOURCE_LOGO_PIXELS, and on
 * its nth retry a new URL, so the browser does not answer it with an earlier
 * try's failure. An uploaded logo has one size and is drawn as it is.
 */
export function channelLogoSrc(url: string, retry = 0): string {
  if (!isSourceLogo(url)) return url;
  const params = [`w=${SOURCE_LOGO_PIXELS}`];
  if (retry > 0) params.push(`retry=${retry}`);
  return `${url}${url.includes("?") ? "&" : "?"}${params.join("&")}`;
}

/**
 * How long a source logo the server is still fetching, or refused for its
 * rate limit, is given before it is asked for again: this long, then twice
 * and four times as long, SOURCE_LOGO_RETRIES times in all.
 */
export const SOURCE_LOGO_RETRY_MS = 3000;
export const SOURCE_LOGO_RETRIES = 3;

/** How many images a page remembers something about, broken or toned. */
const MEMORY = 1000;

/** Sets key in a map that keeps its MEMORY newest keys. */
function remember<V>(map: Map<string, V>, key: string, value: V) {
  map.delete(key);
  map.set(key, value);
  if (map.size > MEMORY) map.delete(map.keys().next().value!);
}

/**
 * How long a logo that failed is not asked for again by any badge on the
 * page. The server stops offering a logo it could not get, so the next read
 * of the channels drops it anyway; this spares the requests until then.
 */
const BROKEN_MS = 10 * 60_000;
const broken = new Map<string, number>();

/** Whether the logo of `identity` failed lately. */
export function knownBroken(identity: string): boolean {
  const until = broken.get(identity);
  return until !== undefined && until > Date.now();
}

/** Remembers that the logo of `identity` failed, for every badge on the page. */
export function markBroken(identity: string) {
  remember(broken, identity, Date.now() + BROKEN_MS);
}

/**
 * Whether an image that failed to load is to be asked for again later and
 * not taken as broken: the server answered that it is still fetching it
 * (503) or that the address asked for too many (429), or the browser does
 * not say what it answered (its record of requests is full, or it keeps
 * none). A 404 or any other answer is final.
 */
export function worthRetrying(src: string): boolean {
  let status: number | undefined;
  try {
    const url = new URL(src, window.location.href).href;
    const entries = performance.getEntriesByName(url);
    const last = entries[entries.length - 1] as
      | (PerformanceEntry & { responseStatus?: number })
      | undefined;
    status = last?.responseStatus;
  } catch {
    status = undefined;
  }
  return !status || status === 503 || status === 429;
}

/**
 * Whether a logo's art is light or dark, judged from its opaque pixels. A
 * logo with no transparency brings its own ground and has no tone.
 */
export type LogoTone = "light" | "dark";

/** What a logo's pixels say of the plate to set it on: its tone, and the colour its art is mostly. */
export interface LogoPalette {
  tone: LogoTone | null;
  /** A CSS colour, or null for art without colour (black, white, grey). */
  color: string | null;
}

// At most MEMORY logos' palettes are kept; the oldest goes first.
const palettes = new Map<string, LogoPalette>();
// Who waits for which logo: a logo that loads tells only its own tiles.
const paletteListeners = new Map<string, Set<() => void>>();

/** What is known of the logo of `identity`; undefined until one of its tiles has loaded. */
export function knownLogoPalette(identity: string): LogoPalette | undefined {
  return palettes.get(identity);
}

/** Calls `listener` when the palette of the logo of `identity` becomes known. */
export function onLogoPalette(identity: string, listener: () => void): () => void {
  let waiting = paletteListeners.get(identity);
  if (!waiting) paletteListeners.set(identity, (waiting = new Set()));
  waiting.add(listener);
  return () => {
    waiting.delete(listener);
    if (waiting.size === 0) paletteListeners.delete(identity);
  };
}

const SAMPLE = 16;
// One small canvas for every logo the page reads.
let sampler: CanvasRenderingContext2D | null | undefined;
function samplerContext(): CanvasRenderingContext2D | null {
  if (sampler === undefined) {
    const canvas = document.createElement("canvas");
    canvas.width = SAMPLE;
    canvas.height = SAMPLE;
    sampler = canvas.getContext("2d", { willReadFrequently: true });
  }
  return sampler;
}

/**
 * The palette of a loaded logo, read once per image from a 16 by 16 copy of
 * it, and remembered by `identity`: a tile drawn again does not flicker, and
 * a list of thousands of channels reads only the logos it has drawn. Both
 * parts are null when the pixels cannot be read (an image from another origin).
 */
export function logoPalette(img: HTMLImageElement, identity: string): LogoPalette {
  const known = palettes.get(identity);
  if (known !== undefined) return known;
  let palette: LogoPalette = { tone: null, color: null };
  try {
    const context = samplerContext();
    if (context) {
      context.clearRect(0, 0, SAMPLE, SAMPLE);
      context.drawImage(img, 0, 0, SAMPLE, SAMPLE);
      palette = logoPaletteOf(context.getImageData(0, 0, SAMPLE, SAMPLE).data);
    }
  } catch {
    // Left without a palette: the tile keeps its plain ground. An image from
    // another origin leaves the canvas unreadable for good, so the next logo
    // gets a new one.
    sampler = undefined;
  }
  remember(palettes, identity, palette);
  for (const listener of paletteListeners.get(identity) ?? []) listener();
  return palette;
}

/** Forgets every palette and the canvas they were read with, for a test that starts over. */
export function resetLogoPalettesForTests() {
  palettes.clear();
  paletteListeners.clear();
  sampler = undefined;
}

/**
 * The tone of a loaded logo: see `logoPalette`. Null when the logo is
 * opaque, its art is mid-grey, or the pixels cannot be read.
 */
export function logoTone(img: HTMLImageElement, identity: string): LogoTone | null {
  return logoPalette(img, identity).tone;
}

/** The palette of RGBA pixels. */
export function logoPaletteOf(pixels: Uint8ClampedArray): LogoPalette {
  return { tone: toneOf(pixels), color: colorOf(pixels) };
}

/**
 * The colour the art is mostly: its pixels' mean, each counted by how much
 * colour it has, so white lettering and black outlines do not grey a mark.
 */
function colorOf(pixels: Uint8ClampedArray): string | null {
  let red = 0;
  let green = 0;
  let blue = 0;
  let weight = 0;
  for (let i = 0; i < pixels.length; i += 4) {
    const alpha = pixels[i + 3]! / 255;
    if (alpha === 0) continue;
    const [r, g, b] = [pixels[i]!, pixels[i + 1]!, pixels[i + 2]!];
    const most = Math.max(r, g, b);
    // Saturation, less for the nearly black: 0 for any grey.
    const chroma = most === 0 ? 0 : ((most - Math.min(r, g, b)) / most) * (most / 255);
    const counted = alpha * chroma * chroma;
    red += r * counted;
    green += g * counted;
    blue += b * counted;
    weight += counted;
  }
  // Too little colour in all of it to call it one.
  if (weight < (pixels.length / 4) * 0.02) return null;
  return `rgb(${Math.round(red / weight)} ${Math.round(green / weight)} ${Math.round(blue / weight)})`;
}

/** The tone of RGBA pixels: see logoTone. */
function toneOf(pixels: Uint8ClampedArray): LogoTone | null {
  let weight = 0;
  let light = 0;
  let clear = 0;
  for (let i = 0; i < pixels.length; i += 4) {
    const alpha = pixels[i + 3]! / 255;
    if (alpha < 0.5) clear++;
    if (alpha === 0) continue;
    // Relative luminance, near enough for a choice of two grounds.
    const luminance =
      (0.2126 * pixels[i]! + 0.7152 * pixels[i + 1]! + 0.0722 * pixels[i + 2]!) / 255;
    light += luminance * alpha;
    weight += alpha;
  }
  const count = pixels.length / 4;
  if (weight === 0 || clear < count * 0.05) return null;
  const mean = light / weight;
  if (mean >= 0.6) return "light";
  if (mean <= 0.45) return "dark";
  return null;
}
