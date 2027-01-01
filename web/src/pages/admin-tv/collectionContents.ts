import { useState } from "react";

import { TV_CHANNEL_IDS_LIMIT, type AdminTvCollection } from "@/api/v2/adminTv";

/**
 * A source group a collection keeps in sync, as the server counts it. One
 * chosen on the page and not saved yet has the counts of the source's list.
 */
export type ContentGroup = AdminTvCollection["groups"][number];
export type GroupRef = Pick<ContentGroup, "source_id" | "group">;

/** Everything a collection holds, as the page edits it. */
export interface CollectionContents {
  /** Its own channels, in the administrator's order. */
  channelIds: string[];
  groups: ContentGroup[];
  /** Channels of those groups it does not hold. */
  leftOut: string[];
}

export const groupKey = (group: GroupRef) => JSON.stringify([group.source_id, group.group]);

export const contentsOf = (collection: AdminTvCollection): CollectionContents => ({
  channelIds: collection.channel_ids,
  groups: collection.groups,
  leftOut: collection.left_out_channel_ids,
});

export const contentsBody = (contents: CollectionContents) => ({
  channel_ids: contents.channelIds,
  groups: contents.groups.map(({ source_id, group }) => ({ source_id, group })),
  left_out_channel_ids: contents.leftOut,
});

const sameList = (a: readonly string[], b: readonly string[]) =>
  a.length === b.length && a.every((id, index) => id === b[index]);

/** The same channels and groups: what a group counts now is the server's, not an edit. */
export const sameContents = (a: CollectionContents, b: CollectionContents) =>
  sameList(a.channelIds, b.channelIds) &&
  sameList(a.groups.map(groupKey), b.groups.map(groupKey)) &&
  sameList([...a.leftOut].sort(), [...b.leftOut].sort());

/** Adds channels at the end of the collection's own. One it left out is held again. */
export function withOwn(now: CollectionContents, ids: readonly string[]): CollectionContents {
  const channelIds = [...new Set([...now.channelIds, ...ids])];
  const held = new Set(channelIds);
  return { ...now, channelIds, leftOut: now.leftOut.filter((id) => !held.has(id)) };
}

/** Starts keeping groups in sync, but for those it keeps already. */
export function withGroups(
  now: CollectionContents,
  groups: readonly ContentGroup[],
): CollectionContents {
  const held = new Set(now.groups.map(groupKey));
  return { ...now, groups: [...now.groups, ...groups.filter((g) => !held.has(groupKey(g)))] };
}

/**
 * Stops keeping a group in sync. `ids` are the channels it has now, when they
 * are known: with `keep` they become the collection's own, but for the ones
 * left out, and either way none of them is left out of anything any more.
 */
export function withoutGroup(
  now: CollectionContents,
  group: GroupRef,
  ids: readonly string[],
  keep: boolean,
): CollectionContents {
  const its = new Set(ids);
  const out = new Set(now.leftOut);
  const groups = now.groups.filter((held) => groupKey(held) !== groupKey(group));
  const rest: CollectionContents = {
    ...now,
    groups,
    // With no group left there is nothing to be left out of, known channel or not.
    leftOut: groups.length === 0 ? [] : now.leftOut.filter((id) => !its.has(id)),
  };
  return keep
    ? withOwn(
        rest,
        ids.filter((id) => !out.has(id)),
      )
    : rest;
}

/** Keeps another group in sync in place of one. What it left out stays left out: a renamed group has the same channels. */
export function withGroupReplaced(
  now: CollectionContents,
  gone: GroupRef,
  next: ContentGroup,
): CollectionContents {
  const held = now.groups.some((group) => groupKey(group) === groupKey(next));
  return {
    ...now,
    groups: now.groups.flatMap((group) =>
      groupKey(group) !== groupKey(gone) ? [group] : held ? [] : [next],
    ),
  };
}

/** Leaves a channel out of the group it comes from, or puts it back. */
export function withLeftOut(
  now: CollectionContents,
  id: string,
  group: GroupRef | undefined,
  out: boolean,
): CollectionContents {
  if (now.leftOut.includes(id) === out) return now;
  const by = out ? 1 : -1;
  return {
    ...now,
    leftOut: out ? [...now.leftOut, id] : now.leftOut.filter((held) => held !== id),
    groups: now.groups.map((held) =>
      group && groupKey(held) === groupKey(group)
        ? {
            ...held,
            channel_count: Math.max(0, held.channel_count - by),
            left_out_count: Math.max(0, held.left_out_count + by),
          }
        : held,
    ),
  };
}

/**
 * The contents being edited. `edit` changes them from what they are at that
 * moment, which matters to an answer that arrives late, such as the ids of a
 * search; one that would make the collection's own list too long changes
 * nothing and sets `overflow`. `replace` puts others in their place (a save, a
 * discard, a reload) and moves `draft` on: what was asked for before is for
 * contents no longer there.
 */
export function useContentsDraft(initial: CollectionContents) {
  const [state, setState] = useState(() => ({ contents: initial, draft: 0, overflow: false }));
  return {
    ...state,
    replace: (contents: CollectionContents) =>
      setState((now) => ({ contents, draft: now.draft + 1, overflow: false })),
    edit: (change: (now: CollectionContents) => CollectionContents) =>
      setState((now) => {
        const contents = change(now.contents);
        return contents.channelIds.length > TV_CHANNEL_IDS_LIMIT
          ? { ...now, overflow: true }
          : { contents, draft: now.draft, overflow: false };
      }),
  };
}
