/** What the server's check says about one folder; `check` is missing until it answers. */
export interface FolderWatchCheck {
  path: string;
  failed: boolean;
  check?: { state: string; filesystem: string; outside_changes_missed: boolean };
}

export type FolderWatchResult =
  | { state: "none" }
  | { state: "checking" }
  | { state: "unknown" }
  /** `path` is the folder to try a change in. */
  | { state: "ready"; path: string }
  | { state: "unsure" | "network" | "limit" | "failed"; path: string; filesystem: string };

// Worst first: one folder Silo can't watch leaves the library with gaps.
const ORDER = ["network", "limit", "failed", "unsure"] as const;

function stateOf(check: NonNullable<FolderWatchCheck["check"]>) {
  switch (check.state) {
    case "monitoring":
      return check.outside_changes_missed ? "unsure" : "ready";
    case "unsupported_filesystem":
      return "network";
    case "limit_reached":
      return "limit";
    default:
      return "failed";
  }
}

/** One answer for a library's folders: the worst of them, named. */
export function folderWatchResult(folders: FolderWatchCheck[]): FolderWatchResult {
  const first = folders[0];
  if (!first) return { state: "none" };
  for (const state of ORDER) {
    const found = folders.find(({ check }) => check && stateOf(check) === state);
    if (found?.check) return { state, path: found.path, filesystem: found.check.filesystem };
  }
  // A check that didn't run says nothing about the folder.
  if (folders.some(({ failed }) => failed)) return { state: "unknown" };
  if (folders.some(({ check }) => !check)) return { state: "checking" };
  return { state: "ready", path: first.path };
}
