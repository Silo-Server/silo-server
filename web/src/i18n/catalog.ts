import type { MessageFormatElement } from "react-intl";

import type { MessageKey } from "@/locales/keys";

/** A generated catalog: message id → precompiled ICU AST. */
export type Messages = Partial<Record<string, MessageFormatElement[]>>;

/**
 * Pseudo-locales (`en-XA` accented and longer, `ar-XB` right-to-left) for
 * finding unconverted text, clipping and mirroring bugs. Only builds with the
 * flag (and `vite dev`) bundle them or let a stored tag select them.
 */
export const PSEUDO_LOCALES_ENABLED =
  import.meta.env.DEV || import.meta.env.VITE_PSEUDO_LOCALES === "1";

/** Admin text: its messages are a separate part of every catalog (vite.config.ts `catalogParts`). */
export const ADMIN_MESSAGE_PREFIX = "web.admin.";

type Loaders = Record<string, () => Promise<Messages>>;

// English is the source and every message's fallback, so its core app part
// ships in the main bundle. The lazy-route extra part and admin part of every
// catalog (English included) and each other language are lazy chunks.
const english = import.meta.glob<Messages>("../locales/en.json", {
  eager: true,
  query: "?part=app",
  import: "default",
})["../locales/en.json"]!;
const englishExtra = import.meta.glob<Messages>("../locales/en.json", {
  query: "?part=extra",
  import: "default",
})["../locales/en.json"]!;
const englishAdmin = import.meta.glob<Messages>("../locales/en.json", {
  query: "?part=admin",
  import: "default",
})["../locales/en.json"]!;

type CatalogPart = "app" | "extra" | "admin";

const translations: Record<CatalogPart, Loaders> = {
  app: import.meta.glob<Messages>(
    ["../locales/*.json", "!../locales/en.json", "!../locales/*-X?.json"],
    { query: "?part=app", import: "default" },
  ),
  extra: import.meta.glob<Messages>(
    ["../locales/*.json", "!../locales/en.json", "!../locales/*-X?.json"],
    { query: "?part=extra", import: "default" },
  ),
  admin: import.meta.glob<Messages>(
    ["../locales/*.json", "!../locales/en.json", "!../locales/*-X?.json"],
    { query: "?part=admin", import: "default" },
  ),
};
// A static `false` drops the globs, and the pseudo chunks, from the build.
const pseudoTranslations: Record<CatalogPart, Loaders> = PSEUDO_LOCALES_ENABLED
  ? {
      app: import.meta.glob<Messages>("../locales/*-X?.json", {
        query: "?part=app",
        import: "default",
      }),
      extra: import.meta.glob<Messages>("../locales/*-X?.json", {
        query: "?part=extra",
        import: "default",
      }),
      admin: import.meta.glob<Messages>("../locales/*-X?.json", {
        query: "?part=admin",
        import: "default",
      }),
    }
  : { app: {}, extra: {}, admin: {} };

let extraEnglish: Messages | undefined;
let extraEnglishLoad: Promise<void> | undefined;

export function loadExtraEnglish(): Promise<void> {
  extraEnglishLoad ??= englishExtra().then(
    (messages) => {
      extraEnglish = messages;
    },
    (error: unknown) => {
      // A failed chunk load (a new release replaced it) may succeed on retry.
      extraEnglishLoad = undefined;
      throw error;
    },
  );
  return extraEnglishLoad;
}

let adminEnglish: Messages | undefined;
let adminEnglishLoad: Promise<void> | undefined;

function loadAdminEnglish(): Promise<void> {
  adminEnglishLoad ??= englishAdmin().then(
    (messages) => {
      adminEnglish = messages;
    },
    (error: unknown) => {
      // A failed chunk load (a new release replaced it) may succeed on retry.
      adminEnglishLoad = undefined;
      throw error;
    },
  );
  return adminEnglishLoad;
}

/**
 * The English message for an id. `keys.ts` guarantees one exists, but a
 * lazy-route extra or admin message is undefined until its part has loaded.
 */
export function englishMessage(id: MessageKey): MessageFormatElement[] | undefined {
  return english[id] ?? extraEnglish?.[id] ?? adminEnglish?.[id];
}

/** Whether the English extra part is loaded, so lazy-route text can render. */
export function extraEnglishLoaded(): boolean {
  return extraEnglish !== undefined;
}

/** Whether the English admin part is loaded, so admin text can render. */
export function adminEnglishLoaded(): boolean {
  return adminEnglish !== undefined;
}

// --- Asking for lazy-route extra text ----------------------------------------

let extraRequestCount = 0;
const extraListeners = new Set<() => void>();
/** The last extra load's failure, until a request retries it. */
let extraLoadError: unknown;
/** Failed extra loads in a row, for the retry backoff. */
let extraFailures = 0;
let extraRetryAt = 0;
const EXTRA_RETRY_MS = 1_000;
const EXTRA_RETRY_MAX_MS = 60_000;

/**
 * Asks for the lazy-route extra part of the catalogs. Lazy routes and dialogs
 * ask before rendering; a missing non-admin message asks too, as a fallback.
 * `LocaleProvider` then loads it for the current language and keeps it loaded
 * across language changes.
 *
 * After a failed load, asking again retries it: at once with `retryNow` (a
 * route or dialog opening), otherwise only once a backoff that doubles with
 * each failure has passed, so text that renders empty while the part is
 * missing cannot loop on a chunk that keeps failing.
 */
export function requestExtraMessages({ retryNow = false }: { retryNow?: boolean } = {}): void {
  if (extraRequestCount > 0 && extraLoadError === undefined) return;
  if (extraLoadError !== undefined && !retryNow && Date.now() < extraRetryAt) return;
  extraLoadError = undefined;
  extraRequestCount += 1;
  for (const listener of extraListeners) listener();
}

export function extraMessagesRequestVersion(): number {
  return extraRequestCount;
}

export function subscribeExtraRequest(listener: () => void): () => void {
  extraListeners.add(listener);
  return () => extraListeners.delete(listener);
}

/**
 * Called by `LocaleProvider` once an extra load settles, after it has applied
 * the result: `failure` is undefined when every part loaded. Without the
 * English part, lazy-route text cannot render; without the language's own, it
 * shows in English. Either way the failure stands until a request retries it.
 */
export function settleExtraLoad(failure: unknown): void {
  if (failure === undefined) {
    extraFailures = 0;
    return;
  }
  extraLoadError = failure;
  extraFailures += 1;
  extraRetryAt =
    Date.now() + Math.min(EXTRA_RETRY_MS * 2 ** (extraFailures - 1), EXTRA_RETRY_MAX_MS);
  for (const listener of extraListeners) listener();
}

export function extraLoadFailure(): unknown {
  return extraLoadError;
}

let localeProviderMounts = 0;

/** Tracks whether a `LocaleProvider` is mounted to fulfill extra-message requests. */
export function registerLocaleProvider(): () => void {
  localeProviderMounts += 1;
  return () => {
    localeProviderMounts = Math.max(0, localeProviderMounts - 1);
    for (const listener of extraListeners) listener();
  };
}

export function hasLocaleProvider(): boolean {
  return localeProviderMounts > 0;
}

// --- Asking for admin text ----------------------------------------------------

let adminWanted = false;
const adminListeners = new Set<() => void>();

/**
 * Asks for the admin part of the catalogs. The admin layout, the setup wizard,
 * and admin surfaces ask on demand; a missing admin message asks too, as a
 * fallback. `LocaleProvider` then loads it for the current language and keeps
 * it loaded across language changes.
 */
export function requestAdminMessages(): void {
  if (adminWanted) return;
  adminWanted = true;
  for (const listener of adminListeners) listener();
}

export function adminMessagesRequested(): boolean {
  return adminWanted;
}

export function subscribeAdminRequest(listener: () => void): () => void {
  adminListeners.add(listener);
  return () => adminListeners.delete(listener);
}

let adminLoadError: unknown;

/**
 * Recorded by `LocaleProvider` when the English admin part failed to load (a
 * chunk a newer release replaced). Like a failed lazy route, it stands until
 * the page reloads.
 */
export function setAdminLoadError(error: unknown): void {
  adminLoadError = error;
  for (const listener of adminListeners) listener();
}

export function adminLoadFailure(): unknown {
  return adminLoadError;
}

function loadPart(tag: string, part: CatalogPart): Promise<Messages> {
  if (tag === "en") return Promise.resolve({});
  const path = `../locales/${tag}.json`;
  const load = translations[part][path] ?? pseudoTranslations[part][path];
  return load ? load() : Promise.resolve({});
}

/**
 * The translated core messages for a language or pseudo-locale, without the
 * English fallback or the extra/admin parts; empty for English and for a
 * language whose catalog is missing.
 */
export function loadTranslations(tag: string): Promise<Messages> {
  return loadPart(tag, "app");
}

/** A language's lazy-route extra messages, or why they failed to load. */
export interface ExtraTranslations {
  /** Empty when the language's own part failed: its extra text shows in English. */
  messages: Messages;
  failure?: unknown;
}

/**
 * The lazy-route extra part of a language's translations. Resolves only once
 * the English extra part has loaded too, so lazy-route text never formats
 * without its fallback, and rejects only when that fails.
 */
export async function loadExtraTranslations(tag: string): Promise<ExtraTranslations> {
  const [extra] = await Promise.all([
    loadPart(tag, "extra").then(
      (messages): ExtraTranslations => ({ messages }),
      (failure: unknown): ExtraTranslations => ({ messages: {}, failure }),
    ),
    loadExtraEnglish(),
  ]);
  return extra;
}

/**
 * The admin part of a language's translations (see `loadTranslations`). It
 * resolves only once the English admin part has loaded too, so admin text
 * never formats without its fallback, and rejects only when that fails:
 * without its own part a language shows admin text in English.
 */
export async function loadAdminTranslations(tag: string): Promise<Messages> {
  const [admin] = await Promise.all([
    loadPart(tag, "admin").catch((): Messages => ({})),
    loadAdminEnglish(),
  ]);
  return admin;
}

/** Loads the English extra part, for tests that render lazy routes outside `LocaleProvider`. */
export function loadExtraEnglishForTests(): Promise<void> {
  return loadExtraEnglish();
}

/** Loads the English admin part, for tests that render admin text outside `LocaleProvider`. */
export function loadAdminEnglishForTests(): Promise<void> {
  return loadAdminEnglish();
}
