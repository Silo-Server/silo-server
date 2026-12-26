/**
 * On Now rows on Home: rows of what live TV has on now, the administrator's
 * and a profile's own. They are not sections: each stands right after one of
 * the profile's Home sections, or at the top, and is read and written here
 * alone.
 */
import {
  captureAdminAuthority,
  requireAdminAuthority,
  type AdminAuthority,
} from "./adminAuthority";
import type { Guarded } from "./adminTv";
import { requiredETag, withETag } from "./etag";
import { v2 } from "./request";
import type { components } from "./schema";

type Schemas = components["schemas"];

export type TVHomeRow = Schemas["TVHomeRow"];
export type TVHomeRowWrite = Schemas["TVHomeRowWrite"];
export type AdminTVHomeRow = Schemas["AdminTVHomeRow"];

/** The acting profile's On Now rows, and the validator a replace is sent with. */
export interface TVHomeRowsRead {
  items: TVHomeRow[];
  etag: string;
}

/**
 * The acting profile's On Now rows in display order. `editing` answers the
 * editor's list: rows it hid, its own rows it no longer sees, and each row's
 * own section.
 */
export async function readTVHomeRows(
  editing: boolean,
  signal?: AbortSignal,
): Promise<TVHomeRowsRead> {
  const { body, etag } = await withETag("GET /api/v2/tv/home-rows", {
    query: editing ? { editing: true } : {},
    signal,
  });
  return { items: body.items, etag };
}

/**
 * Replaces the acting profile's On Now rows, in display order, over the rows
 * read under `etag`; answers the rows' validator after the write.
 */
export async function replaceTVHomeRows(items: TVHomeRowWrite[], etag: string): Promise<string> {
  const written = await withETag("PUT /api/v2/tv/home-rows", {
    body: { items },
    headers: { "If-Match": requiredETag(etag) },
    retryAuthentication: false,
  });
  return written.etag;
}

/** Deletes the acting profile's own On Now rows and its choices. */
export async function resetTVHomeRows(): Promise<void> {
  await v2("DELETE /api/v2/tv/home-rows", {});
}

/** The administrator's On Now rows, with the validator a replace needs. */
export async function readAdminTVHomeRows(
  profileContext: AdminAuthority = captureAdminAuthority(),
): Promise<Guarded<AdminTVHomeRow[]>> {
  requireAdminAuthority(profileContext);
  const { body, etag } = await withETag("GET /api/v2/admin/tv/home-rows", { profileContext });
  requireAdminAuthority(profileContext);
  return { value: body.items, etag, profileContext };
}

/** Replaces the administrator's On Now rows over the rows read. */
export async function replaceAdminTVHomeRows(
  read: Guarded<AdminTVHomeRow[]>,
  items: AdminTVHomeRow[],
): Promise<Guarded<AdminTVHomeRow[]>> {
  const { profileContext } = read;
  requireAdminAuthority(profileContext);
  const { body, etag } = await withETag("PUT /api/v2/admin/tv/home-rows", {
    body: { items },
    headers: { "If-Match": requiredETag(read.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return { value: body.items, etag, profileContext };
}
