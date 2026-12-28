import type { CreateLibraryRequest } from "@/api/types";
import { librarySettingSupport } from "@/components/admin/libraries/libraryTypes";
import { PROVIDER_TRAILER_KINDS } from "@/lib/extraKinds";

/**
 * Where media is usually mounted, in the order to look. The first is where the
 * documented Compose file puts MEDIA_ROOT.
 */
export const MEDIA_ROOTS = ["/mnt/media", "/media", "/data/media", "/data"] as const;

/**
 * Folder names that say what they hold. Only names with one meaning belong
 * here, because their folders start chosen: "Anime" or "Kids" can hold films,
 * shows or both, and a library scanned under the wrong type stays wrong after
 * its type is corrected.
 */
const TYPE_BY_FOLDER_NAME = new Map([
  ["movie", "movies"],
  ["movies", "movies"],
  ["film", "movies"],
  ["films", "movies"],
  ["tv", "series"],
  ["tv show", "series"],
  ["tv shows", "series"],
  ["tvshows", "series"],
  ["tv series", "series"],
  ["television", "series"],
  ["shows", "series"],
  ["series", "series"],
  ["audiobook", "audiobooks"],
  ["audiobooks", "audiobooks"],
  ["ebook", "ebooks"],
  ["ebooks", "ebooks"],
  ["manga", "manga"],
  ["podcast", "podcasts"],
  ["podcasts", "podcasts"],
]);

/** Folders that NAS systems and download clients leave beside media. */
const NOT_MEDIA = new Set([
  "lost+found",
  "downloads",
  "download",
  "torrents",
  "usenet",
  "incomplete",
  "backup",
  "backups",
  "tmp",
  "temp",
]);

export function folderName(path: string): string {
  return path.split("/").filter(Boolean).at(-1) ?? path;
}

/** A folder's name with separators read as spaces: "TV_Shows" is "tv shows". */
function plainName(path: string): string {
  return folderName(path)
    .toLowerCase()
    .replace(/[\s._-]+/g, " ")
    .trim();
}

export function isMediaCandidate(path: string): boolean {
  const name = folderName(path);
  return !/^[.@#$]/.test(name) && !NOT_MEDIA.has(name.toLowerCase());
}

/**
 * The library type a folder's name states, or "" when the admin has to say.
 * "Movies 4K" and "movies4k" are still films.
 */
export function typeForFolder(path: string): string {
  const name = plainName(path);
  const kind = name.replace(/^(?:4k|uhd) | ?(?:4k|uhd)$/g, "");
  return TYPE_BY_FOLDER_NAME.get(kind) ?? "";
}

/** Folders whose type is known first, then by name, so the likely ones lead. */
export function sortFolders(folders: string[]): string[] {
  const unknown = (path: string) => (typeForFolder(path) === "" ? 1 : 0);
  return [...folders].sort(
    (a, b) => unknown(a) - unknown(b) || folderName(a).localeCompare(folderName(b)),
  );
}

/** A library name from a folder's: "tv_shows" becomes "TV Shows", "movies4k" "Movies 4K". */
export function libraryNameForFolder(path: string): string {
  const spaced = folderName(path)
    .replace(/[_.]+/g, " ")
    .replace(/([a-z])(4k|uhd)$/i, "$1 $2");
  return spaced
    .trim()
    .split(/\s+/)
    .map((word) => {
      if (/^(?:tv|4k|uhd)$/i.test(word)) return word.toUpperCase();
      // A name someone capitalised already stays as they wrote it.
      return word === word.toLowerCase() ? word.charAt(0).toUpperCase() + word.slice(1) : word;
    })
    .join(" ");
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

/** The folders not already part of a library. */
export function withoutAddedFolders(folders: string[], added: string[]): string[] {
  return folders.filter((folder) => !added.some((path) => foldersOverlap(path, folder)));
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
 * The create request for a folder, with the defaults the library editor uses:
 * intro detection follows the type, and each type that has trailers gets all
 * kinds. The server fills in its own metadata providers.
 */
export function libraryRequest(folder: {
  path: string;
  name: string;
  type: string;
  language: string;
}): CreateLibraryRequest {
  const support = librarySettingSupport(folder.type);
  return {
    name: folder.name.trim(),
    paths: [folder.path],
    type: folder.type,
    metadata_language: folder.language,
    intro_detection_enabled: support.introDetection && !support.creditsOnlyDetection,
    trailer_kinds: support.trailers ? [...PROVIDER_TRAILER_KINDS] : [],
    realtime_monitoring: true,
  };
}
