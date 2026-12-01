import { v2 } from "./request";
import type { components } from "./schema";

export type AdminMetadataItem = components["schemas"]["AdminMetadataItem"];
export type AdminMetadataItemType = AdminMetadataItem["type"];
export type AdminMetadataItemFilter = "locked" | "missing_artwork";

/** Rows per Metadata Manager page; the server answers at most 200. */
export const ADMIN_METADATA_ITEMS_PAGE_SIZE = 50;

export interface AdminMetadataItemsQuery {
  /** Omitted lists every enabled library. */
  libraryId?: string;
  q?: string;
  type?: AdminMetadataItemType;
  /** An item must match each filter. */
  filters?: AdminMetadataItemFilter[];
}

export interface AdminMetadataItemsPage {
  items: AdminMetadataItem[];
  nextCursor?: string;
}

export async function listAdminMetadataItems(
  query: AdminMetadataItemsQuery,
  cursor: string | undefined,
  signal?: AbortSignal,
): Promise<AdminMetadataItemsPage> {
  const page = await v2("GET /api/v2/admin/metadata/items", {
    query: {
      library_id: query.libraryId || undefined,
      q: query.q?.trim() || undefined,
      type: query.type,
      filter: query.filters?.length ? query.filters : undefined,
      cursor,
      limit: ADMIN_METADATA_ITEMS_PAGE_SIZE,
    },
    signal,
  });
  return {
    items: page.items,
    nextCursor: page.page?.has_more ? page.page.next_cursor : undefined,
  };
}
