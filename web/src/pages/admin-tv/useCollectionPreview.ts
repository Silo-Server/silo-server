import { keepPreviousData, useQuery } from "@tanstack/react-query";

import {
  adminTvScope,
  captureAdminTvAuthority,
  listAdminTvChannelPage,
  type AdminTvChannel,
  type AdminTvChannelFilter,
  type AdminTvCollection,
} from "@/api/v2/adminTv";
import { captureProfileRequestContext } from "@/api/client";
import { adminTvKeys } from "@/hooks/queries/admin/tv";
import { formatLocale } from "@/lib/appLocale";

import {
  contentsBody,
  sameContents,
  contentsOf,
  type CollectionContents,
} from "./collectionContents";
import type { CollectionOrder } from "./tvDrafts";

/** Channels the preview shows. */
export const PREVIEW_CHANNELS = 12;
/** Read of each list. */
const READ = 50;
/** The most ids one read of channels takes. */
const MAX_IDS = 200;
/** Own channels an unsaved preview reads, in as many reads as that takes. */
const MAX_OWN = 1000;
/** Groups an unsaved preview reads: the first of them fill it. */
const MAX_GROUPS = 12;

/**
 * The first channels of a collection as viewers are shown them, with the
 * edits on the page. Saved contents are read from the collection itself;
 * edited ones are put together from its own channels and its groups.
 */
export function useCollectionPreview(
  collection: AdminTvCollection,
  contents: CollectionContents,
  order: CollectionOrder,
) {
  const context = captureProfileRequestContext();
  const saved = sameContents(contents, contentsOf(collection));
  const body = contentsBody(contents);
  const own = body.channel_ids.slice(0, MAX_OWN);
  const groups = body.groups.slice(0, MAX_GROUPS);
  return useQuery({
    queryKey: [
      ...adminTvKeys.channels(adminTvScope(context)),
      "collectionPreview",
      collection.id,
      saved,
      order,
      own,
      groups,
      body.left_out_channel_ids,
    ] as const,
    queryFn: async ({ signal }) => {
      const authority = context ?? captureAdminTvAuthority();
      const sort = order === "name" ? "name" : "number";
      const read = async (filter: AdminTvChannelFilter, limit = READ) =>
        (
          await listAdminTvChannelPage(
            { ...filter, available: true, listed: true, sort, limit },
            authority,
            signal,
          )
        ).items;
      if (saved && order !== "manual")
        return (await read({ collection_id: collection.id })).slice(0, PREVIEW_CHANNELS);

      const passed = new Set([...body.channel_ids, ...body.left_out_channel_ids]);
      // What a group gives: read on past the channels left out of it, until
      // the preview is full or the group ends.
      const readSynced = async (filter: AdminTvChannelFilter) => {
        const rows: AdminTvChannel[] = [];
        let cursor: string | undefined;
        do {
          const page = await listAdminTvChannelPage(
            {
              ...filter,
              available: true,
              listed: true,
              sort,
              limit: cursor ? MAX_IDS : READ,
              ...(cursor ? { cursor } : {}),
            },
            authority,
            signal,
          );
          rows.push(...page.items.filter((channel) => !passed.has(channel.id)));
          cursor = page.nextCursor;
        } while (cursor && rows.length < PREVIEW_CHANNELS);
        return rows;
      };
      // In manual order the first ones that are on fill it; sorted, any can.
      const readOwn = async () => {
        const rows: AdminTvChannel[] = [];
        for (let at = 0; at < own.length; at += MAX_IDS) {
          if (order === "manual" && rows.length >= PREVIEW_CHANNELS) break;
          rows.push(...(await read({ ids: own.slice(at, at + MAX_IDS) }, MAX_IDS)));
        }
        return rows;
      };
      const [mine, ...lists] = await Promise.all([
        readOwn(),
        ...(groups.length === 0
          ? []
          : saved
            ? [read({ collection_id: collection.id })]
            : groups.map((group) =>
                readSynced({ source_id: group.source_id, source_group: group.group }),
              )),
      ]);
      const synced = lists.flat().filter((channel) => !passed.has(channel.id));
      const numbers = new Intl.Collator(formatLocale(), { numeric: true });
      const compare = (a: AdminTvChannel, b: AdminTvChannel) =>
        (sort === "number"
          ? Number(!a.number) - Number(!b.number) || numbers.compare(a.number ?? "", b.number ?? "")
          : 0) || numbers.compare(a.name, b.name);
      if (order === "manual") {
        const place = new Map(own.map((id, index) => [id, index]));
        mine.sort((a, b) => place.get(a.id)! - place.get(b.id)!);
        return [...mine, ...synced.sort(compare)].slice(0, PREVIEW_CHANNELS);
      }
      return [...mine, ...synced].sort(compare).slice(0, PREVIEW_CHANNELS);
    },
    enabled: context !== null,
    retry: false,
    staleTime: 30_000,
    placeholderData: keepPreviousData,
  });
}
