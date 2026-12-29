import type { NodePathMapping } from "@/api/types";

/** One editable mapping row; `id` keys the row across edits. */
export interface NodePathMappingDraft extends NodePathMapping {
  id: string;
}

let nextDraftId = 0;

export function newNodePathMappingDraft(mapping?: NodePathMapping): NodePathMappingDraft {
  nextDraftId += 1;
  return {
    id: `node-path-mapping-${nextDraftId}`,
    server_path: mapping?.server_path ?? "",
    node_path: mapping?.node_path ?? "",
  };
}

/**
 * The rows to send: blank rows dropped, paths trimmed. The server stores them
 * cleaned, so "/Volumes/media/" and "/Volumes/media" are one folder.
 */
export function nodePathMappingsToSend(rows: NodePathMappingDraft[]): NodePathMapping[] {
  return rows
    .map((row) => ({ server_path: row.server_path.trim(), node_path: row.node_path.trim() }))
    .filter((row) => row.server_path !== "" || row.node_path !== "");
}

/** A row the server would refuse: a side left empty or not a full path. */
export function isIncompleteNodePathMapping(row: NodePathMappingDraft): boolean {
  const server = row.server_path.trim();
  const node = row.node_path.trim();
  if (server === "" && node === "") return false;
  return !server.startsWith("/") || !node.startsWith("/") || server === "/" || node === "/";
}
