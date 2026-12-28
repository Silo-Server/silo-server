import { useQuery } from "@tanstack/react-query";

import { V2ProblemError, v2 } from "@/api/v2/request";
import { adminKeys } from "@/hooks/queries/keys";

import { isMediaCandidate, MEDIA_ROOTS } from "./mediaFolders";

const FOLDER_LIMIT = 50;
const MAX_PAGES = 4;

export type MediaRoot =
  | { state: "found"; path: string; folders: string[]; more: boolean }
  /** The folder is there and has no folders in it: a flat library, or an empty mount. */
  | { state: "empty"; path: string }
  | { state: "unreadable"; path: string }
  | { state: "missing" };

/** Reads the first usual media folder that has folders in it. */
async function findMediaRoot(signal: AbortSignal): Promise<MediaRoot> {
  let empty: MediaRoot | undefined;
  for (const path of MEDIA_ROOTS) {
    let folders: string[] = [];
    let cursor: string | undefined;
    try {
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
    } catch (err) {
      if (err instanceof V2ProblemError && err.status === 404) continue;
      // The server answers 400 for a folder that exists and won't open. Stop
      // there: looking further would call a permission problem a missing mount.
      if (err instanceof V2ProblemError && err.status === 400) return { state: "unreadable", path };
      throw err;
    }
    // Still more to read is not "no folders": the list stays out, and the folder
    // browser opens here.
    if (folders.length > 0 || cursor) {
      return { state: "found", path, folders, more: cursor !== undefined };
    }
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
