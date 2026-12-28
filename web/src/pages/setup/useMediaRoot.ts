import { useQuery } from "@tanstack/react-query";

import { V2ProblemError, v2 } from "@/api/v2/request";
import { adminKeys } from "@/hooks/queries/keys";

import { isMediaCandidate, MEDIA_ROOTS, typeForFolder } from "./mediaFolders";

const FOLDER_LIMIT = 50;
const MAX_PAGES = 4;

export type MediaRoot =
  | { state: "found"; path: string; folders: string[]; more: boolean }
  /** The folder is there and has no folders in it: a flat library, or an empty mount. */
  | { state: "empty"; path: string }
  | { state: "unreadable"; path: string }
  | { state: "missing" };

/** A folder's own folders that can hold media, and whether there are more. */
async function readFolders(path: string, signal: AbortSignal) {
  let folders: string[] = [];
  let cursor: string | undefined;
  // A page can hold nothing but system folders, with media on the next.
  for (let page = 0; page < MAX_PAGES && folders.length === 0; page++) {
    const result = await v2("GET /api/v2/admin/filesystem/browse", {
      query: { path, limit: FOLDER_LIMIT, cursor },
      signal,
    });
    folders = result.items.map((entry) => entry.path).filter(isMediaCandidate);
    cursor = result.page?.has_more ? result.page.next_cursor : undefined;
    if (!cursor) break;
  }
  return { folders, more: cursor !== undefined };
}

/**
 * Steps into a folder that stands alone, as /mnt/media/media does when a whole
 * drive is mounted. Only when enough of its folders say what they hold: the
 * lone one can be a library itself, with a title or an artist called Television.
 */
async function insideLoneFolder(path: string, signal: AbortSignal): Promise<MediaRoot | null> {
  if (typeForFolder(path) !== "") return null;
  try {
    const inner = await readFolders(path, signal);
    const known = inner.folders.filter((folder) => typeForFolder(folder) !== "").length;
    if (known === 0 || (known === 1 && inner.folders.length > 2)) return null;
    return { state: "found", path, ...inner };
  } catch (err) {
    // The folder itself is still worth offering when it won't open.
    if (err instanceof V2ProblemError && (err.status === 400 || err.status === 404)) return null;
    throw err;
  }
}

/** Reads the first usual media folder that has folders in it. */
async function findMediaRoot(signal: AbortSignal): Promise<MediaRoot> {
  let empty: MediaRoot | undefined;
  for (const path of MEDIA_ROOTS) {
    let read: Awaited<ReturnType<typeof readFolders>>;
    try {
      read = await readFolders(path, signal);
    } catch (err) {
      if (err instanceof V2ProblemError && err.status === 404) continue;
      // The server answers 400 for a folder that exists and won't open. Stop
      // there: looking further would call a permission problem a missing mount.
      if (err instanceof V2ProblemError && err.status === 400) return { state: "unreadable", path };
      throw err;
    }
    const [lone, second] = read.folders;
    if (lone !== undefined && second === undefined && !read.more) {
      const inside = await insideLoneFolder(lone, signal);
      if (inside) return inside;
    }
    // Still more to read is not "no folders": the list stays out, and the folder
    // browser opens here.
    if (lone !== undefined || read.more) return { state: "found", path, ...read };
    empty ??= { state: "empty", path };
  }
  return empty ?? { state: "missing" };
}

export function useMediaRoot() {
  return useQuery({
    queryKey: [...adminKeys.filesystemBrowse("setup-media-root")],
    queryFn: ({ signal }) => findMediaRoot(signal),
    staleTime: 0,
    retry: 1,
  });
}
