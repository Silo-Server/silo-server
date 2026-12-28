import type { CreateLibraryRequest } from "@/api/types";
import { librarySettingSupport } from "@/components/admin/libraries/libraryTypes";
import { PROVIDER_TRAILER_KINDS } from "@/lib/extraKinds";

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
 * The metadata language that matches the interface's. Libraries take bare ISO
 * 639-1 codes, so a regional tag loses its region, and Norwegian Bokmål, which
 * the interface calls "nb", is "no" there.
 */
export function metadataLanguageFor(appLanguage: string, offered: readonly string[]): string {
  const base = appLanguage.split("-")[0]?.toLowerCase() ?? "";
  const code = base === "nb" ? "no" : base;
  return offered.includes(code) ? code : "en";
}

/**
 * The create request for a library, with the defaults the library editor uses:
 * intro detection follows the type, and each type that has trailers gets all
 * kinds. The server fills in its own metadata providers.
 */
export function libraryRequest(library: {
  paths: string[];
  name: string;
  type: string;
  language: string;
}): CreateLibraryRequest {
  const support = librarySettingSupport(library.type);
  return {
    name: library.name.trim(),
    paths: library.paths,
    type: library.type,
    metadata_language: library.language,
    intro_detection_enabled: support.introDetection && !support.creditsOnlyDetection,
    trailer_kinds: support.trailers ? [...PROVIDER_TRAILER_KINDS] : [],
    realtime_monitoring: true,
  };
}
