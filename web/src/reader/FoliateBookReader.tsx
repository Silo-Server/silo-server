import {
  captureEbookProgressIntent,
  fetchEbookReaderProgress,
  saveEbookReaderProgress,
  type EbookProgressIntent,
  type EbookReaderProgress,
  type EbookReaderProgressPayload,
} from "./ebookProgressApi";
export { fetchEbookReaderProgress, saveEbookReaderProgress } from "./ebookProgressApi";
export type { EbookReaderProgress, EbookReaderProgressPayload } from "./ebookProgressApi";
import {
  forwardRef,
  useCallback,
  useEffect,
  useEffectEvent,
  useImperativeHandle,
  useRef,
  useState,
} from "react";
import { type QueryClient, useQueryClient } from "@tanstack/react-query";
import { readEbookBlob } from "@/api/v2/ebookFile";

import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import type { FileVersion } from "@/api/types";
import { ebookKeys } from "@/hooks/queries/keys";
import { expireEditionProgress } from "@/hooks/queries/mediaSurfaceRefresh";
import { applyEditionProgress } from "@/hooks/queries/playbackProgressCache";
import { useT } from "@/i18n";
import type { EbookReaderAnnotation } from "@/reader/ebookReaderApi";
import { DocumentLoader, type BookDoc, type TOCItem } from "@/reader/readest/libs/document";

type FoliateViewElement = HTMLElement & {
  open: (book: BookDoc) => Promise<void>;
  close?: () => void;
  init: (options: { lastLocation: string }) => Promise<void>;
  goToFraction: (fraction: number) => Promise<void>;
  goTo?: (href: string) => void;
  getCFI?: (index: number, range: Range) => string;
  addAnnotation?: (
    annotation: { value: string; color?: string; style?: string; note?: string },
    remove?: boolean,
  ) => void;
  deselect?: () => void;
  next?: () => void;
  prev?: () => void;
  search?: (
    options: ReaderSearchOptions & { query: string; limit?: number; signal?: AbortSignal },
  ) => AsyncGenerator<FoliateSearchResult>;
  clearSearch?: () => void;
  renderer?: HTMLElement & {
    primaryIndex?: number;
    containerPosition?: number;
    getContents?: () => Array<{ doc: Document; index?: number }>;
    setStyles?: (css: string) => void;
    render?: () => Promise<void>;
  };
};

export type ReaderLoadState = {
  objectUrl: string;
  filename: string;
};

export type RestoreProgressTarget =
  | { type: "location"; location: string }
  | { type: "fraction"; fraction: number };

export type FoliateBookReaderHandle = {
  next: () => void;
  prev: () => void;
  goTo: (href: string) => void;
  goToFraction: (fraction: number) => Promise<void>;
  // Resolves null when a newer search, clearSearch, or closing the book replaced it.
  search: (query: string) => Promise<ReaderSearchOutcome | null>;
  clearSearch: () => void;
  clearSelection: () => void;
  createSelectionAnnotation: () => ReaderSelection | null;
  getReadableText: () => string;
};

export type ReaderTheme = "light" | "sepia" | "dark";
export type ReaderFlow = "paginated" | "scrolled";
export type ReaderSpread = "auto" | "none";
export type ReaderWritingMode = "auto" | "horizontal-tb" | "vertical-rl";

export type ReaderSettings = {
  theme: ReaderTheme;
  fontFamily: string;
  fontSize: number;
  fontWeight: number;
  hyphenation: boolean;
  lineHeight: number;
  margin: number;
  maxWidth: number;
  spread: ReaderSpread;
  flow: ReaderFlow;
  fontBrightness: number;
  rtl: boolean;
  writingMode: ReaderWritingMode;
  readingRuler: boolean;
  readingRulerTop: number;
};

type ReaderReadyState = {
  toc: TOCItem[];
};

// Whole-book search stops after this many matches.
export const READER_SEARCH_RESULT_LIMIT = 1000;

export type ReaderSearchOutcome = {
  results: ReaderSearchResult[];
  // More matches exist past READER_SEARCH_RESULT_LIMIT.
  truncated: boolean;
};

export type ReaderSearchOptions = {
  matchCase?: boolean;
  matchDiacritics?: boolean;
  matchWholeWords?: boolean;
  scope?: "book" | "section";
};

export type ReaderSearchResult = {
  cfi: string;
  label?: string;
  excerpt?: string;
};

export type ReaderSelection = {
  cfi: string;
  rect: {
    height: number;
    left: number;
    top: number;
    width: number;
  };
  selectedText: string;
};

// foliate's search reports each match's context as text before, the match, and text after.
type FoliateSearchExcerpt = { pre?: string; match?: string; post?: string };

type FoliateSearchResult = {
  cfi?: string;
  excerpt?: FoliateSearchExcerpt;
  label?: string;
  section?: { label?: string; href?: string };
  subitems?: Array<{
    cfi?: string;
    excerpt?: FoliateSearchExcerpt;
    label?: string;
  }>;
  // The last result of a search whose matches ran past its limit.
  truncated?: boolean;
};

type RelocateDetail = {
  cfi?: string;
  // Why the renderer reported a location. It says "anchor" when it laid the same place
  // out again, such as after a page loaded or the window or side panel resized.
  reason?: string;
  location?: {
    current?: number;
    total?: number;
  };
};

// foliate book documents expose destroy() to release cached resource blob URLs,
// but the readest BookDoc interface does not declare it.
type DisposableBookDoc = BookDoc & { destroy?: () => void };

const READEST_FORMATS = new Set(["epub", "pdf", "mobi", "azw", "azw3", "cbz", "cbr", "fb2", "fbz"]);

export const READER_FONT_STACKS = {
  inherit: "inherit",
  serif: 'ui-serif, Georgia, Cambria, "Times New Roman", Times, serif',
  sans: 'ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif',
  mono: 'ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace',
} as const;

// Font values persisted before the reader switched to generic stacks; without this
// mapping the font select renders blank for settings saved by older builds.
const LEGACY_READER_FONT_ALIASES: Record<string, string> = {
  "Inter, ui-sans-serif, system-ui, sans-serif": READER_FONT_STACKS.sans,
  "Georgia, serif": READER_FONT_STACKS.serif,
  "Merriweather, Georgia, serif": READER_FONT_STACKS.serif,
  "ui-serif, Georgia, Cambria, serif": READER_FONT_STACKS.serif,
};

export const DEFAULT_READER_SETTINGS: ReaderSettings = {
  theme: "light",
  fontFamily: READER_FONT_STACKS.inherit,
  fontSize: 112,
  fontWeight: 400,
  hyphenation: true,
  lineHeight: 1.65,
  margin: 24,
  maxWidth: 74,
  spread: "auto",
  flow: "paginated",
  fontBrightness: 100,
  rtl: false,
  writingMode: "auto",
  readingRuler: false,
  readingRulerTop: 50,
};

export function ebookReaderProgressQueryKey(contentID: string | undefined) {
  return ebookKeys.readerProgress(contentID);
}

export function cacheEbookReaderProgress(
  queryClient: QueryClient,
  contentID: string,
  progress: EbookReaderProgress,
) {
  applyEditionProgress(queryClient, contentID, progress.progress);
  // The server decides when a book counts as read.
  expireEditionProgress(queryClient, contentID, "book");
}

type ReaderFile = Pick<FileVersion, "file_name" | "file_path" | "container">;

export function readerFileFormat(file: ReaderFile | undefined): string {
  if (!file) return "";
  const fileName = file.file_name || file.file_path || "";
  if (fileName.toLowerCase().endsWith(".fb2.zip")) return "fbz";
  const extension = /\.([a-z0-9]+)$/i.exec(fileName)?.[1]?.toLowerCase() ?? "";
  const container = file.container?.trim().toLowerCase();
  const normalizedContainer = container ? container.replace(/^\./, "") : "";
  if (normalizedContainer && normalizedContainer !== "zip" && normalizedContainer !== "rar") {
    return normalizedContainer;
  }
  return extension || normalizedContainer;
}

export function isReaderSupportedFile(file: ReaderFile | undefined): boolean {
  return READEST_FORMATS.has(readerFileFormat(file));
}

export function readerMimeType(format: string): string {
  switch (format.toLowerCase()) {
    case "epub":
      return "application/epub+zip";
    case "pdf":
      return "application/pdf";
    case "mobi":
      return "application/x-mobipocket-ebook";
    case "azw":
      return "application/vnd.amazon.ebook";
    case "azw3":
      return "application/vnd.amazon.mobi8-ebook";
    case "cbz":
      return "application/vnd.comicbook+zip";
    case "cbr":
      return "application/vnd.comicbook-rar";
    case "fb2":
      return "application/x-fictionbook+xml";
    case "fbz":
      return "application/x-zip-compressed-fb2";
    default:
      return "application/octet-stream";
  }
}

export function progressFromRelocate(
  detail: RelocateDetail,
  fileID: number,
): EbookReaderProgressPayload | null {
  const current = detail.location?.current ?? 0;
  const total = detail.location?.total ?? 0;
  if (total <= 0 || current < 0) return null;
  const progress = Math.min(1, Math.max(0, (current + 1) / total));
  const cfi = typeof detail.cfi === "string" ? detail.cfi.trim() : "";
  return {
    file_id: fileID,
    location: cfi || `fraction:${progress.toFixed(6)}`,
    progress,
  };
}

function clampFraction(value: number): number {
  return Math.min(1, Math.max(0, value));
}

/**
 * Parses a stored reader location into a navigation target. Locations are either
 * raw CFI/href strings or synthetic `fraction:<n>` values (used for bookmarks and
 * progress in formats without CFIs), which foliate cannot resolve directly.
 */
export function parseReaderLocation(
  location: string | null | undefined,
): RestoreProgressTarget | null {
  if (typeof location !== "string") return null;
  const trimmed = location.trim();
  if (!trimmed) return null;
  if (trimmed.startsWith("fraction:")) {
    const value = Number(trimmed.slice("fraction:".length));
    if (!Number.isFinite(value)) return null;
    return { type: "fraction", fraction: clampFraction(value) };
  }
  return { type: "location", location: trimmed };
}

export function restoreProgressTarget(
  progress: Pick<EbookReaderProgress, "file_id" | "location" | "progress"> | null | undefined,
): RestoreProgressTarget | null {
  if (!progress || typeof progress.location !== "string") return null;
  const location = progress.location.trim();
  const target = parseReaderLocation(location);
  if (target) return target;
  // A malformed fraction location can still be restored from the stored progress value.
  if (location.startsWith("fraction:") && Number.isFinite(progress.progress)) {
    return { type: "fraction", fraction: clampFraction(progress.progress) };
  }
  return null;
}

// Mirrors EbookFinishedProgressThreshold on the server, which keeps a finished
// book's progress at or above it even while the book is read again.
const FINISHED_PROGRESS = 0.9;

/**
 * Whether a file can reopen at the exact saved place. A location only resolves in the
 * file it was saved from, and only if this reader wrote it: other clients save their
 * own kinds, such as Android's `page:9` for a PDF.
 */
function hasExactPlace(saved: EbookReaderProgress, fileID: number): boolean {
  return saved.file_id === fileID && /^(epubcfi\(|fraction:)/.test(saved.location.trim());
}

/**
 * Where to open a file, given the book's saved place. Without an exact place it opens
 * at the same fraction instead. A finished book's saved fraction can be left over from
 * an earlier read, so there it uses the one this reader last showed, if any.
 */
function openingTarget(
  saved: EbookReaderProgress | null,
  fileID: number,
  readFraction: number | null,
): RestoreProgressTarget | null {
  if (!saved) return null;
  if (hasExactPlace(saved, fileID)) return restoreProgressTarget(saved);
  const fraction = saved.progress < FINISHED_PROGRESS ? saved.progress : (readFraction ?? 0);
  return fraction > 0 ? { type: "fraction", fraction } : null;
}

export function formatReaderProgress(progress: number | null | undefined): string | null {
  if (typeof progress !== "number" || !Number.isFinite(progress)) return null;
  const bounded = Math.min(1, Math.max(0, progress));
  return `${Math.round(bounded * 100)}%`;
}

function clampNumber(value: unknown, fallback: number, min: number, max: number): number {
  const number = typeof value === "number" ? value : Number(value);
  if (!Number.isFinite(number)) return fallback;
  return Math.min(max, Math.max(min, number));
}

function isReaderTheme(value: unknown): value is ReaderTheme {
  return value === "light" || value === "sepia" || value === "dark";
}

function isReaderFlow(value: unknown): value is ReaderFlow {
  return value === "paginated" || value === "scrolled";
}

function isReaderSpread(value: unknown): value is ReaderSpread {
  return value === "auto" || value === "none";
}

function isReaderWritingMode(value: unknown): value is ReaderWritingMode {
  return value === "auto" || value === "horizontal-tb" || value === "vertical-rl";
}

function normalizeReaderFontFamily(value: unknown): string {
  if (typeof value !== "string" || !value.trim()) return DEFAULT_READER_SETTINGS.fontFamily;
  const trimmed = value.trim();
  return LEGACY_READER_FONT_ALIASES[trimmed] ?? trimmed;
}

export function normalizeReaderSettings(settings?: Partial<ReaderSettings>): ReaderSettings {
  return {
    theme: isReaderTheme(settings?.theme) ? settings.theme : DEFAULT_READER_SETTINGS.theme,
    fontFamily: normalizeReaderFontFamily(settings?.fontFamily),
    fontSize: clampNumber(settings?.fontSize, DEFAULT_READER_SETTINGS.fontSize, 80, 180),
    fontWeight: clampNumber(settings?.fontWeight, DEFAULT_READER_SETTINGS.fontWeight, 300, 800),
    hyphenation:
      typeof settings?.hyphenation === "boolean"
        ? settings.hyphenation
        : DEFAULT_READER_SETTINGS.hyphenation,
    lineHeight: clampNumber(settings?.lineHeight, DEFAULT_READER_SETTINGS.lineHeight, 1.1, 2.4),
    margin: clampNumber(settings?.margin, DEFAULT_READER_SETTINGS.margin, 0, 64),
    maxWidth: clampNumber(settings?.maxWidth, DEFAULT_READER_SETTINGS.maxWidth, 42, 96),
    spread: isReaderSpread(settings?.spread) ? settings.spread : DEFAULT_READER_SETTINGS.spread,
    flow: isReaderFlow(settings?.flow) ? settings.flow : DEFAULT_READER_SETTINGS.flow,
    fontBrightness: clampNumber(
      settings?.fontBrightness,
      DEFAULT_READER_SETTINGS.fontBrightness,
      70,
      125,
    ),
    rtl: typeof settings?.rtl === "boolean" ? settings.rtl : DEFAULT_READER_SETTINGS.rtl,
    writingMode: isReaderWritingMode(settings?.writingMode)
      ? settings.writingMode
      : DEFAULT_READER_SETTINGS.writingMode,
    readingRuler:
      typeof settings?.readingRuler === "boolean"
        ? settings.readingRuler
        : DEFAULT_READER_SETTINGS.readingRuler,
    readingRulerTop: clampNumber(
      settings?.readingRulerTop,
      DEFAULT_READER_SETTINGS.readingRulerTop,
      0,
      100,
    ),
  };
}

function readerColors(theme: ReaderTheme) {
  switch (theme) {
    case "dark":
      return {
        background: "#111827",
        foreground: "#f8fafc",
        link: "#93c5fd",
        scheme: "dark",
      };
    case "sepia":
      return {
        background: "#f4ecd8",
        foreground: "#2f261b",
        link: "#8b5a2b",
        scheme: "light",
      };
    default:
      return {
        background: "#ffffff",
        foreground: "#171717",
        link: "#2563eb",
        scheme: "light",
      };
  }
}

export function readerStyles(settings: ReaderSettings = DEFAULT_READER_SETTINGS) {
  const colors = readerColors(settings.theme);
  const contentMaxWidth = settings.flow === "scrolled" ? "none" : `${settings.maxWidth}ch`;
  return `
    :root {
      --theme-bg-color: ${colors.background};
      --theme-fg-color: ${colors.foreground};
      --override-color: true;
      color-scheme: ${colors.scheme};
    }
    html, body {
      background: ${colors.background} !important;
      color: ${colors.foreground} !important;
      font-family: ${settings.fontFamily} !important;
      font-size: ${settings.fontSize}% !important;
      font-weight: ${settings.fontWeight} !important;
      hyphens: ${settings.hyphenation ? "auto" : "none"} !important;
      line-height: ${settings.lineHeight} !important;
      max-width: ${contentMaxWidth} !important;
      direction: ${settings.rtl ? "rtl" : "inherit"} !important;
      writing-mode: ${settings.writingMode === "auto" ? "inherit" : settings.writingMode} !important;
      filter: brightness(${settings.fontBrightness}%) !important;
    }
    body :where(p, span, div, li, blockquote, h1, h2, h3, h4, h5, h6,
                em, i, strong, b, code, pre, td, th, caption, figcaption,
                dt, dd, small, sub, sup, cite, q, mark) {
      color: ${colors.foreground} !important;
    }
    p, li, blockquote { margin-block: 0.75em !important; }
    a { color: ${colors.link} !important; }
  `;
}

export function readerRendererAttributes(settings: ReaderSettings) {
  const scrolled = settings.flow === "scrolled";
  const maxInlinePx = Math.round(settings.maxWidth * 10);
  return {
    flow: scrolled ? "scrolled" : null,
    gap: "7%",
    margin: `${settings.margin}px`,
    maxInlineSize: scrolled ? "9999px" : `${maxInlinePx}px`,
    maxColumnCount: scrolled ? "1" : settings.spread === "none" ? "1" : "2",
  };
}

function searchResultLabel(result: FoliateSearchResult, item?: { label?: string }): string {
  return item?.label || result.label || result.section?.label || "";
}

function searchExcerptText(excerpt?: FoliateSearchExcerpt): string | undefined {
  if (!excerpt) return undefined;
  return `${excerpt.pre ?? ""}${excerpt.match ?? ""}${excerpt.post ?? ""}`;
}

function flattenSearchResult(result: FoliateSearchResult): ReaderSearchResult[] {
  const direct = result.cfi
    ? [
        {
          cfi: result.cfi,
          label: searchResultLabel(result),
          excerpt: searchExcerptText(result.excerpt),
        },
      ]
    : [];
  const subitems = result.subitems ?? [];
  return direct.concat(
    subitems
      .filter((item) => typeof item.cfi === "string" && item.cfi.trim() !== "")
      .map((item) => ({
        cfi: item.cfi || "",
        label: searchResultLabel(result, item),
        excerpt: searchExcerptText(item.excerpt),
      })),
  );
}

type FoliateBookReaderProps = {
  contentID: string;
  file: FileVersion;
  title: string;
  annotations?: EbookReaderAnnotation[];
  settings?: Partial<ReaderSettings>;
  onFileLoaded?: (state: ReaderLoadState | null) => void;
  onProgressChange?: (progress: number | null) => void;
  onReady?: (state: ReaderReadyState) => void;
  onSelectionChange?: (selection: ReaderSelection | null) => void;
};

const FoliateBookReader = forwardRef<FoliateBookReaderHandle, FoliateBookReaderProps>(
  function FoliateBookReader(
    {
      contentID,
      file,
      title,
      annotations = [],
      settings,
      onFileLoaded,
      onProgressChange,
      onReady,
      onSelectionChange,
    },
    ref,
  ) {
    const t = useT();
    const queryClient = useQueryClient();
    const containerRef = useRef<HTMLDivElement>(null);
    const viewRef = useRef<FoliateViewElement | null>(null);
    const initializedRef = useRef(false);
    // How far into the book the reader last was. Unlike the saved progress, it is
    // right for a finished book that is being read again, so it survives a file switch.
    const readPlaceRef = useRef<{ contentID: string; fraction: number } | null>(null);
    const saveTimerRef = useRef<number | null>(null);
    const pendingProgressRef = useRef<EbookProgressIntent | null>(null);
    const progressSaveSeqRef = useRef(0);
    const settingsRef = useRef(normalizeReaderSettings(settings));
    const appliedRendererKeyRef = useRef("");
    const annotationsRef = useRef<EbookReaderAnnotation[]>(annotations);
    const drawnCfisRef = useRef<Set<string>>(new Set());
    const selectionCleanupRef = useRef<(() => void)[]>([]);
    // The one live search; a newer search, clearSearch, or closing its view aborts it.
    const searchRef = useRef<{ view: FoliateViewElement; controller: AbortController } | null>(
      null,
    );
    const [loading, setLoading] = useState(true);
    // null is a failure with no message of its own; its fallback text resolves at
    // render so a language change does not reopen the book.
    const [error, setError] = useState<string | null>("");
    const errorText = error ?? t("web.reader.error.openFailed");

    const applyReaderSettings = useCallback((nextSettings: Partial<ReaderSettings> | undefined) => {
      const normalized = normalizeReaderSettings(nextSettings);
      settingsRef.current = normalized;
      const renderer = viewRef.current?.renderer;
      if (!renderer) return;
      const styles = readerStyles(normalized);
      const attributes = readerRendererAttributes(normalized);
      // Settings such as the reading ruler never reach the renderer; re-styling and
      // re-rendering the book for those (or for any no-op update) causes visible jank.
      const rendererKey = JSON.stringify([styles, attributes]);
      if (rendererKey === appliedRendererKeyRef.current) return;
      appliedRendererKeyRef.current = rendererKey;
      renderer.setStyles?.(styles);
      renderer.setAttribute("gap", attributes.gap);
      renderer.setAttribute("margin", attributes.margin);
      renderer.setAttribute("max-inline-size", attributes.maxInlineSize);
      renderer.setAttribute("max-column-count", attributes.maxColumnCount);
      if (attributes.flow) {
        renderer.setAttribute("flow", attributes.flow);
      } else {
        renderer.removeAttribute("flow");
      }
      void renderer.render?.();
    }, []);

    const format = readerFileFormat(file);
    const drawAnnotations = useCallback(() => {
      const view = viewRef.current;
      if (!view?.addAnnotation) return;
      // A book's highlights come from all its files, and in another format the same
      // position holds other words. Highlights saved before the format was recorded
      // are drawn in every format.
      const drawable = annotationsRef.current.filter(
        ({ kind, cfi_range, metadata }) =>
          kind !== "bookmark" && cfi_range && (!metadata?.format || metadata.format === format),
      );
      const activeCfis = new Set(drawable.map((annotation) => annotation.cfi_range || ""));
      for (const cfi of drawnCfisRef.current) {
        if (!activeCfis.has(cfi)) {
          view.addAnnotation({ value: cfi }, true);
          drawnCfisRef.current.delete(cfi);
        }
      }
      for (const annotation of drawable) {
        if (!annotation.cfi_range) continue;
        if (drawnCfisRef.current.has(annotation.cfi_range)) continue;
        view.addAnnotation({
          value: annotation.cfi_range,
          color: annotation.color || "#facc15",
          style: annotation.style || "highlight",
          note: annotation.note || undefined,
        });
        drawnCfisRef.current.add(annotation.cfi_range);
      }
    }, [format]);

    const createSelectionAnnotation = useCallback((): ReaderSelection | null => {
      const view = viewRef.current;
      const contents = view?.renderer?.getContents?.() ?? [];
      if (!view?.getCFI) return null;
      for (const content of contents) {
        const selection = content.doc.getSelection();
        if (!selection || selection.isCollapsed || selection.rangeCount === 0) continue;
        const selectedText = selection.toString().trim();
        if (!selectedText) continue;
        const range = selection.getRangeAt(0);
        const cfi = view.getCFI(content.index ?? 0, range);
        const rangeRect = range.getBoundingClientRect();
        const frameRect = content.doc.defaultView?.frameElement?.getBoundingClientRect();
        return {
          cfi,
          selectedText,
          rect: {
            height: rangeRect.height,
            left: rangeRect.left + (frameRect?.left ?? 0),
            top: rangeRect.top + (frameRect?.top ?? 0),
            width: rangeRect.width,
          },
        };
      }
      return null;
    }, []);

    const emitSelectionChange = useCallback(() => {
      onSelectionChange?.(createSelectionAnnotation());
    }, [createSelectionAnnotation, onSelectionChange]);

    const attachSelectionListeners = useCallback(() => {
      for (const cleanup of selectionCleanupRef.current) cleanup();
      selectionCleanupRef.current = [];
      const contents = viewRef.current?.renderer?.getContents?.() ?? [];
      for (const content of contents) {
        const doc = content.doc;
        const handler = () => window.setTimeout(emitSelectionChange, 0);
        doc.addEventListener("selectionchange", handler);
        doc.addEventListener("pointerup", handler);
        doc.addEventListener("keyup", handler);
        selectionCleanupRef.current.push(() => {
          doc.removeEventListener("selectionchange", handler);
          doc.removeEventListener("pointerup", handler);
          doc.removeEventListener("keyup", handler);
        });
      }
    }, [emitSelectionChange]);

    const getReadableText = useCallback(() => {
      const contents = viewRef.current?.renderer?.getContents?.() ?? [];
      for (const content of contents) {
        const selectedText = content.doc.getSelection()?.toString().trim();
        if (selectedText) return selectedText;
      }
      const primaryIndex = viewRef.current?.renderer?.primaryIndex;
      const primary = contents.find((content) => content.index === primaryIndex) ?? contents[0];
      return (primary?.doc.body?.innerText ?? "").replace(/\s+/g, " ").trim().slice(0, 5000);
    }, []);

    useImperativeHandle(
      ref,
      () => ({
        next: () => viewRef.current?.next?.(),
        prev: () => viewRef.current?.prev?.(),
        goTo: (href: string) => viewRef.current?.goTo?.(href),
        goToFraction: async (fraction: number) => {
          await viewRef.current?.goToFraction(Math.min(1, Math.max(0, fraction)));
        },
        search: async (query: string) => {
          searchRef.current?.controller.abort();
          searchRef.current = null;
          const trimmed = query.trim();
          const view = viewRef.current;
          if (!trimmed || !view?.search) return { results: [], truncated: false };
          const search = { view, controller: new AbortController() };
          searchRef.current = search;
          const { signal } = search.controller;
          const results: ReaderSearchResult[] = [];
          let truncated = false;
          try {
            for await (const result of view.search({
              query: trimmed,
              scope: "book",
              limit: READER_SEARCH_RESULT_LIMIT,
              signal,
            })) {
              if (signal.aborted) return null;
              if (result.truncated) truncated = true;
              results.push(...flattenSearchResult(result));
            }
          } catch (error) {
            // A book closed under the search can fail its section loads.
            if (signal.aborted) return null;
            throw error;
          } finally {
            if (searchRef.current === search) searchRef.current = null;
          }
          if (signal.aborted) return null;
          return { results, truncated };
        },
        clearSearch: () => {
          searchRef.current?.controller.abort();
          searchRef.current = null;
          viewRef.current?.clearSearch?.();
        },
        clearSelection: () => {
          viewRef.current?.deselect?.();
          onSelectionChange?.(null);
        },
        createSelectionAnnotation,
        getReadableText,
      }),
      [createSelectionAnnotation, getReadableText, onSelectionChange],
    );

    useEffect(() => {
      applyReaderSettings(settings);
    }, [applyReaderSettings, settings]);

    useEffect(() => {
      annotationsRef.current = annotations;
      drawAnnotations();
    }, [annotations, drawAnnotations]);

    const fileID = file.file_id;
    // These can change under the open file. To open it again would go back to an old place.
    const readOpening = useEffectEvent(() => ({ file, title }));

    useEffect(() => {
      const { file, title } = readOpening();
      const progressAuthority = captureProfileRequestContext();
      let cancelled = false;
      let objectUrl: string | null = null;
      let openedBook: DisposableBookDoc | null = null;
      let openedView: FoliateViewElement | null = null;
      setLoading(true);
      setError("");
      onFileLoaded?.(null);
      onProgressChange?.(null);

      // Releases everything this effect run created. It runs from the effect
      // cleanup and again from late continuations of a superseded open(); it is
      // idempotent and never touches resources owned by a newer run.
      const disposeOpenArtifacts = () => {
        if (openedView) {
          if (searchRef.current?.view === openedView) {
            searchRef.current.controller.abort();
            searchRef.current = null;
          }
          openedView.close?.();
          openedView.remove();
          if (viewRef.current === openedView) {
            viewRef.current = null;
          }
          openedView = null;
        }
        if (openedBook) {
          openedBook.destroy?.();
          openedBook = null;
        }
        if (objectUrl) {
          URL.revokeObjectURL(objectUrl);
          objectUrl = null;
        }
      };

      // Progress is deliberately per-content (one record per book): reading on in
      // another format overwrites this position, keeping "your place in the book"
      // shared across formats.
      const flushProgress = (options?: { keepalive?: boolean }) => {
        const pending = pendingProgressRef.current;
        if (!pending) return;
        pendingProgressRef.current = null;
        const seq = ++progressSaveSeqRef.current;
        if (options?.keepalive) {
          // The page may be unloading; fire a keepalive PUT so the write survives
          // teardown. The response cannot be observed, so skip cache updates.
          void saveEbookReaderProgress(contentID, pending, true).catch(() => {
            // Best-effort during unload; the captured event and authority stay fixed.
          });
          return;
        }
        saveEbookReaderProgress(contentID, pending).then(
          (saved) => {
            // Saves can resolve out of order; only the newest may cache its response.
            if (
              seq === progressSaveSeqRef.current &&
              isCapturedProfileAuthorityActive(pending.profileContext)
            ) {
              cacheEbookReaderProgress(queryClient, contentID, saved);
            }
          },
          () => {
            // Progress saves are best-effort; the next relocate retries.
          },
        );
      };

      const scheduleProgressSave = (progress: EbookReaderProgressPayload) => {
        pendingProgressRef.current = captureEbookProgressIntent(progress, progressAuthority);
        if (saveTimerRef.current !== null) {
          window.clearTimeout(saveTimerRef.current);
        }
        saveTimerRef.current = window.setTimeout(() => {
          saveTimerRef.current = null;
          flushProgress();
        }, 800);
      };

      const flushProgressOnVisibilityChange = () => {
        if (document.visibilityState === "hidden") {
          // The page is still alive when it merely hides, so use the normal
          // authenticated path, which can refresh an expired access token.
          // Keepalive (no refresh possible) is reserved for pagehide.
          flushProgress();
        }
      };
      const flushProgressOnPageHide = () => flushProgress({ keepalive: true });

      async function open() {
        try {
          const [blob, savedProgress] = await Promise.all([
            readEbookBlob(contentID, fileID, progressAuthority),
            fetchEbookReaderProgress(contentID),
          ]);
          if (cancelled) return;

          objectUrl = URL.createObjectURL(blob);
          const filename = file.file_name || `${title}.${format || "ebook"}`;
          onFileLoaded?.({ objectUrl, filename });
          const documentFile = new File([blob], filename, {
            type: blob.type || readerMimeType(format),
          });
          const { book } = await new DocumentLoader(documentFile).open();
          openedBook = book as DisposableBookDoc;
          if (cancelled) {
            disposeOpenArtifacts();
            return;
          }

          const [{ Overlayer }] = await Promise.all([
            import("foliate-js/overlayer.js"),
            import("foliate-js/view.js"),
          ]);
          if (cancelled) {
            disposeOpenArtifacts();
            return;
          }
          const view = document.createElement("foliate-view") as FoliateViewElement;
          openedView = view;
          viewRef.current = view;
          containerRef.current?.replaceChildren(view);
          // foliate has already removed the old mark, so draw before returning or a
          // highlight on screen blinks each time it is sent again.
          view.addEventListener("draw-annotation", (event: Event) => {
            const detail = (
              event as CustomEvent<{
                annotation: { color?: string; style?: string };
                draw: (fn: unknown, options?: Record<string, unknown>) => void;
              }>
            ).detail;
            const style = detail.annotation.style || "highlight";
            const color = detail.annotation.color || "#facc15";
            const draw =
              style === "underline"
                ? Overlayer.underline
                : style === "squiggly"
                  ? Overlayer.squiggly
                  : Overlayer.highlight;
            detail.draw(draw, { color });
          });
          view.addEventListener("external-link", (event: Event) => {
            // The vendored foliate view would open the link itself via
            // globalThis.open(href, "_blank") with no noopener and no scheme
            // filter (reverse tabnabbing, javascript: URLs). Cancel its default
            // and open only safe schemes without an opener reference.
            event.preventDefault();
            const href = (event as CustomEvent<{ href?: unknown }>).detail?.href;
            if (typeof href !== "string") return;
            let scheme = "";
            try {
              scheme = new URL(href).protocol;
            } catch {
              return;
            }
            if (scheme === "http:" || scheme === "https:") {
              window.open(href, "_blank", "noopener,noreferrer");
            }
          });
          view.addEventListener("create-overlay", () => {
            attachSelectionListeners();
            // foliate draws only into loaded sections, so a highlight sent before
            // this one loaded has not been drawn here. Send them all again.
            drawnCfisRef.current.clear();
            drawAnnotations();
          });
          // Without an exact place the file opens near the saved one at best. Until the
          // reader moves from there, saving would replace the exact place with that.
          let atOpening = savedProgress != null && !hasExactPlace(savedProgress, fileID);
          let openedLocation: string | null = null;
          let openedPosition: number | undefined;
          view.addEventListener("relocate", (event: Event) => {
            // Only the run that owns the live view may save progress for its file;
            // a superseded view firing late relocates must not overwrite it.
            if (viewRef.current !== view) return;
            const { detail } = event as CustomEvent<RelocateDetail>;
            const progress = progressFromRelocate(detail, fileID);
            if (!progress) return;
            if (initializedRef.current) onProgressChange?.(progress.progress);
            if (atOpening) {
              // Scrolled PDF and comic pages report where they opened only after
              // the scroll settles, so there the first report is the opening one.
              // The text renderer reports once more after its own scrolling, and can
              // then name the chapter that ends on the page instead of the one that starts.
              const position = view.renderer?.containerPosition;
              if (
                !initializedRef.current ||
                openedLocation === null ||
                detail.reason === "anchor" ||
                (detail.reason === "container-scroll" && position === openedPosition)
              ) {
                openedLocation = progress.location;
                openedPosition = position;
              }
              // A contents jump counts even if a layout report named its target first.
              const jumped = initializedRef.current && detail.reason === "navigation";
              if (progress.location === openedLocation && !jumped) return;
              atOpening = false;
            }
            readPlaceRef.current = { contentID, fraction: progress.progress };
            if (initializedRef.current) scheduleProgressSave(progress);
          });
          await view.open(book);
          if (cancelled) {
            disposeOpenArtifacts();
            return;
          }
          onReady?.({ toc: book.toc ?? [] });
          applyReaderSettings(settingsRef.current);
          attachSelectionListeners();
          drawAnnotations();
          const readPlace = readPlaceRef.current;
          const restoreTarget = openingTarget(
            savedProgress,
            fileID,
            readPlace?.contentID === contentID ? readPlace.fraction : null,
          );
          if (savedProgress && restoreTarget?.type === "location") {
            onProgressChange?.(savedProgress.progress);
            await view.init({ lastLocation: restoreTarget.location });
          } else if (restoreTarget?.type === "fraction") {
            onProgressChange?.(restoreTarget.fraction);
            await view.goToFraction(restoreTarget.fraction);
          } else {
            await view.goToFraction(0);
          }
          if (cancelled) {
            disposeOpenArtifacts();
            return;
          }
          initializedRef.current = true;
          setLoading(false);
        } catch (err) {
          if (cancelled) {
            disposeOpenArtifacts();
            return;
          }
          setError(err instanceof Error ? err.message : null);
          setLoading(false);
        }
      }

      void open();
      const drawnCfis = drawnCfisRef.current;
      document.addEventListener("visibilitychange", flushProgressOnVisibilityChange);
      window.addEventListener("pagehide", flushProgressOnPageHide);
      return () => {
        cancelled = true;
        initializedRef.current = false;
        document.removeEventListener("visibilitychange", flushProgressOnVisibilityChange);
        window.removeEventListener("pagehide", flushProgressOnPageHide);
        if (saveTimerRef.current !== null) {
          window.clearTimeout(saveTimerRef.current);
          saveTimerRef.current = null;
        }
        flushProgress();
        disposeOpenArtifacts();
        appliedRendererKeyRef.current = "";
        for (const cleanup of selectionCleanupRef.current) cleanup();
        selectionCleanupRef.current = [];
        drawnCfis.clear();
        onFileLoaded?.(null);
        onProgressChange?.(null);
        // A selection left from this file must not be saved as the next one's.
        onSelectionChange?.(null);
      };
    }, [
      applyReaderSettings,
      attachSelectionListeners,
      contentID,
      drawAnnotations,
      fileID,
      format,
      onFileLoaded,
      onProgressChange,
      onReady,
      onSelectionChange,
      queryClient,
    ]);

    return (
      <div className="relative h-full w-full overflow-hidden bg-white text-neutral-950">
        <div ref={containerRef} className="h-full w-full" />
        {loading && !errorText && (
          <div className="absolute inset-0 flex items-center justify-center bg-white text-sm text-neutral-500">
            {t("web.reader.loading")}
          </div>
        )}
        {errorText && (
          <div className="absolute inset-0 flex items-center justify-center bg-white p-6 text-center text-sm text-red-600">
            {errorText}
          </div>
        )}
      </div>
    );
  },
);

export default FoliateBookReader;
