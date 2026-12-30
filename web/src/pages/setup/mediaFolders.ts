import type { CreateLibraryRequest, Library } from "@/api/types";
import { NEW_LIBRARY_DEFAULTS } from "@/components/admin/libraries/useLibrarySettings";

/**
 * Where media is usually mounted, in the order to look. The first is where the
 * documented Compose file puts MEDIA_ROOT.
 */
export const MEDIA_ROOTS = ["/mnt/media", "/media", "/data/media", "/data"] as const;

/** The folder one is in, where the browser opens to find its neighbours. */
export function parentFolder(path: string): string {
  return (
    trimSlash(path)
      .replace(/[^/]*$/, "")
      .replace(/(.)\/$/, "$1") || "/"
  );
}

function trimSlash(path: string): string {
  return path.length > 1 ? path.replace(/\/+$/, "") : path;
}

/** Whether one folder is the other, or holds it. */
export function foldersOverlap(a: string, b: string): boolean {
  const first = trimSlash(a);
  const second = trimSlash(b);
  const within = (outer: string, inner: string) =>
    inner === outer || inner.startsWith(outer === "/" ? "/" : `${outer}/`);
  return within(first, second) || within(second, first);
}

export function sameFolders(a: readonly string[], b: readonly string[]): boolean {
  return a.length === b.length && a.every((path) => b.includes(path));
}

/**
 * A library's folders after an edit. Saving replaces the whole list, so the
 * edit is applied to the folders it has now, not to the ones it had when the
 * editor opened: another admin's change in between stays.
 */
export function changedFolders(
  opened: readonly string[],
  edited: readonly string[],
  now: readonly string[],
): string[] {
  const removed = opened.filter((path) => !edited.includes(path));
  const added = edited.filter((path) => !opened.includes(path) && !now.includes(path));
  return [...now.filter((path) => !removed.includes(path)), ...added];
}

/**
 * The base metadata language that matches the interface's. Setup's default
 * picker uses bare ISO 639-1 codes and calls Norwegian Bokmål "no".
 */
export function metadataLanguageFor(appLanguage: string, offered: readonly string[]): string {
  const base = appLanguage.split("-")[0]?.toLowerCase() ?? "";
  const code = base === "nb" ? "no" : base;
  return offered.includes(code) ? code : "en";
}

/** The effective language of a library write, matching the library read model. */
export function requestedMetadataLanguage(
  body: Pick<CreateLibraryRequest, "metadata_language" | "metadata_locale">,
): string | undefined {
  return body.metadata_locale ?? body.metadata_language;
}

/** The settings a library has otherwise than `body` asks for. */
export function missingSettings(
  library: Library,
  body: Partial<CreateLibraryRequest>,
): Partial<CreateLibraryRequest> {
  return changedSettings(library, { ...NEW_LIBRARY_DEFAULTS, ...body });
}

/**
 * The settings an edit changes. The rest is left out of the update, so another
 * admin's change to it since the editor opened stays.
 */
export function changedSettings(
  was: Library,
  body: Partial<CreateLibraryRequest>,
): Partial<CreateLibraryRequest> {
  const languageChanged = requestedMetadataLanguage(body) !== was.metadata_language;
  return Object.fromEntries(
    Object.entries(body).filter(([key, value]) => {
      if (key === "metadata_language" || key === "metadata_locale") return languageChanged;
      return JSON.stringify(value) !== JSON.stringify(was[key as keyof Library]);
    }),
  );
}
