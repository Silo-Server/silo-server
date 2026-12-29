import type { GuideListFilter } from "@/lib/tv/guideBlocks";
import { LIVE_PATH } from "@/lib/tv/paths";

/** The most channels an On Now row shows: one block of the TV On Now read. */
export const ON_NOW_MOST_SHOWN = 50;

/** Where an On Now row reads its channels from. */
export type OnNowSourceKind = "favorites" | "collection" | "group";

/** An On Now row's config: its source, and the collection or group it names. */
export interface OnNowSource {
  source: OnNowSourceKind;
  collection_id?: string;
  group?: string;
}

/** A row's config read as an On Now source; favorites where it names none. */
export function onNowSourceOf(config: Record<string, unknown>): OnNowSource {
  const source =
    config.source === "collection" || config.source === "group" ? config.source : "favorites";
  const text = (value: unknown) => (typeof value === "string" && value.trim() ? value : undefined);
  return {
    source,
    ...(source === "collection" && text(config.collection_id)
      ? { collection_id: text(config.collection_id) }
      : {}),
    ...(source === "group" && text(config.group) ? { group: text(config.group) } : {}),
  };
}

/**
 * The config with its source set to next, keeping nothing of the source
 * before: the server takes collection_id with the collection source alone,
 * and group with the group source alone.
 */
export function withOnNowSource(
  config: Record<string, unknown>,
  next: OnNowSource,
): Record<string, unknown> {
  const { source: _source, collection_id: _collection, group: _group, ...rest } = config;
  return { ...rest, ...onNowSourceOf({ ...next }) };
}

/** Whether the config names all its source needs: a collection or a group when it is one. */
export function onNowSourceComplete(config: Record<string, unknown>): boolean {
  const source = onNowSourceOf(config);
  if (source.source === "collection") return source.collection_id !== undefined;
  if (source.source === "group") return source.group !== undefined;
  return true;
}

/** The On Now read's filter for a row's source. */
export function onNowFilterOf(source: OnNowSource): GuideListFilter {
  switch (source.source) {
    case "favorites":
      return { favoritesOnly: true };
    case "collection":
      return { collectionId: source.collection_id };
    case "group":
      return { group: source.group };
  }
}

/** The Live TV page's On Now on the row's channels: where its "See all" goes. */
export function liveTVHrefOf(source: OnNowSource): string {
  const params = new URLSearchParams({ view: "on-now" });
  if (source.source === "favorites") params.set("show", "favorites");
  else if (source.source === "collection" && source.collection_id)
    params.set("collection", source.collection_id);
  else if (source.source === "group" && source.group) params.set("group", source.group);
  return `${LIVE_PATH}?${params}`;
}
