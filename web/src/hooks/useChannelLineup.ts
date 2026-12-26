import { useState } from "react";
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";

import { isNotFoundProblem } from "@/api/v2/request";
import { readTVChannels, type TVChannel } from "@/api/v2/tv";
import {
  usePersonalLineup,
  readOfLineup,
  retryTVRead,
  tvKeys,
  tvRead,
  useTVProfileId,
} from "@/hooks/queries/tv";
import {
  NEIGHBOURS_EACH_SIDE,
  placeIn,
  reachesEnd,
  reachesStart,
  type LineupWindow,
} from "@/lib/tv/lineupWindow";

/**
 * One end of the lineup: its first channel, or its last. Not asked until
 * `enabled`. The last is asked for by its place, `total - 1`, which is right
 * whatever the channels' numbers are (a channel with no number sorts after
 * every numbered one, so no number reaches the last).
 *
 * null is "there is none to go to": the lineup is empty.
 */
function useLineupEnd(end: "first" | "last", enabled: boolean, total = 0, refreshOnMount = false) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const includePersonal = usePersonalLineup();
  const membership = includePersonal ? { include_personal: true } : {};
  const place = Math.max(0, total - 1);
  return useQuery({
    // The last channel's place is the lineup's length: another length is another read.
    queryKey: [
      ...tvKeys.lineup(profileId),
      "end",
      end,
      end === "last" ? total : 0,
      includePersonal,
    ] as const,
    queryFn: async ({ signal }): Promise<TVChannel | null> => {
      const read = (query: Parameters<typeof readTVChannels>[0]) =>
        tvRead(queryClient, profileId, () =>
          readTVChannels({ limit: 1, ...membership, ...query }, signal),
        );
      // Judged by the revision rule: a late answer of an older lineup is read again.
      let { answer: page } = await readOfLineup(
        queryClient,
        profileId,
        () =>
          readTVChannels(
            { limit: 1, ...membership, ...(end === "last" ? { offset: place } : {}) },
            signal,
          ),
        (answer) => answer.lineup_revision,
      );
      if (end === "first") return page.items[0] ?? null;
      // The lineup got shorter since it was counted: the page before its end is its last.
      if (page.items.length === 0 && page.position?.previous_cursor)
        page = await read({ cursor: page.position.previous_cursor });
      return page.items.at(-1) ?? null;
    },
    enabled,
    staleTime: refreshOnMount ? 0 : 60 * 1000,
    retry: retryTVRead,
  });
}

/** The lineup's first channel: where the player opens with no channel remembered. */
export function useFirstChannel(options?: { enabled?: boolean; refreshOnMount?: boolean }) {
  return useLineupEnd("first", options?.enabled ?? true, 0, options?.refreshOnMount);
}

/**
 * What the player needs of the lineup around the channel it plays: the
 * channel itself as the lists have it, whether the lists hold it, and the
 * channels channel up and channel down go to.
 *
 * It reads a few channels each side of the playing one, in one small request
 * whatever the lineup's length, and never the lineup. Channel up and down
 * within that stretch ask nothing; a press that comes near its end reads the
 * stretch around the new channel, before it is needed. At an end of the
 * lineup the other end is read (one channel), so the keys wrap round.
 *
 * A channel the lists do not hold (the profile unlisted it, or it is gone)
 * answers "not found" to that read: the first channel is then where both
 * keys go. Until the read has said, the keys go nowhere: a place
 * not known yet is not a channel outside the lists.
 */
export function useChannelLineup(channelId: string) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const includePersonal = usePersonalLineup();
  const membership = includePersonal ? { include_personal: true } : {};
  // The channel the stretch held was read around. It stays while the viewer
  // steps inside the stretch, so a press costs nothing.
  const [anchor, setAnchor] = useState(channelId);
  const around = useQuery({
    queryKey: [...tvKeys.lineupWindows(profileId), anchor, includePersonal] as const,
    queryFn: async ({ signal }): Promise<LineupWindow | null> => {
      try {
        const { answer: page } = await readOfLineup(
          queryClient,
          profileId,
          () =>
            readTVChannels(
              { ...membership, around: anchor, limit: 2 * NEIGHBOURS_EACH_SIDE + 1 },
              signal,
            ),
          (answer) => answer.lineup_revision,
        );
        return {
          items: page.items,
          offset: page.position?.offset ?? 0,
          total: page.position?.total ?? 0,
        };
      } catch (error) {
        // The lists do not hold the channel: an answer, not a failure.
        if (isNotFoundProblem(error)) return null;
        throw error;
      }
    },
    // The stretch before stays while the next one is read.
    placeholderData: keepPreviousData,
    staleTime: 60 * 1000,
    retry: retryTVRead,
  });
  const held = around.data ?? undefined;
  const place = placeIn(held, channelId);
  // The read around `anchor` has answered, or failed: what is held is not left over from before.
  const answered = !around.isPlaceholderData && (around.data !== undefined || around.isError);
  // Out of the stretch: read around this channel now, whatever read is on its
  // way (it is for somewhere else, and is cut short). Near an end of the
  // stretch that the lineup goes on past: read on, once the read before has
  // answered, so a run of presses is not a run of requests.
  if (anchor !== channelId && (place.index < 0 || (answered && place.nearOpenEdge)))
    setAnchor(channelId);

  // Not held by the lists: the read around it answered "not found".
  const unlisted = anchor === channelId && answered && !around.isError && place.index < 0;
  const listed = place.index >= 0 ? true : unlisted ? false : undefined;
  const first = useLineupEnd("first", unlisted || place.wantsFirst);
  const last = useLineupEnd("last", place.wantsLast, held?.total);
  // An end read earlier is not this lineup's end unless it was asked for now.
  const firstRead = unlisted || place.wantsFirst ? (first.data ?? undefined) : undefined;
  const firstChannel = held && reachesStart(held) ? held.items[0] : firstRead;
  const lastChannel =
    held && reachesEnd(held)
      ? held.items.at(-1)
      : place.wantsLast
        ? (last.data ?? undefined)
        : undefined;

  // The channel as the lists have it: in the stretch held, or one of the ends
  // (going round the end of the lineup lands on a channel already read).
  const found =
    held?.items.find((channel) => channel.id === channelId) ??
    [first.data, last.data].find((channel) => channel?.id === channelId) ??
    undefined;
  // The lists are read again when the lineup changes, around a channel that
  // may be gone or have moved away: until the stretch around this one is in,
  // the channel is as it was last known, so the player stays up.
  const [known, setKnown] = useState(found);
  if (found && found !== known) setKnown(found);
  const channel = found ?? (known?.id === channelId && !unlisted ? known : undefined);

  // Past the lineup's last channel is its first, and before its first its last.
  const wrapUp = held && reachesEnd(held) ? firstChannel : undefined;
  const wrapDown = held && reachesStart(held) ? lastChannel : undefined;
  // A channel outside the lists has no place in them: both keys go to the first channel.
  const up = unlisted ? firstChannel : place.index < 0 ? undefined : (place.after ?? wrapUp);
  const down = unlisted ? firstChannel : place.index < 0 ? undefined : (place.before ?? wrapDown);
  return {
    /** The playing channel as the lists have it; undefined while unknown, and when they do not hold it. */
    channel,
    /** Whether the lists hold the channel; undefined until the read has said. */
    listed,
    /** The lists could not be read. The channel still tunes and plays. */
    isError: anchor === channelId && around.isError,
    /** Where channel up and channel down go; undefined when there is nowhere else to go, or not known yet. */
    upId: up && up.id !== channelId ? up.id : undefined,
    downId: down && down.id !== channelId ? down.id : undefined,
    /** A read that may yet say where they go is on its way. */
    reading: around.isFetching || first.isFetching || last.isFetching,
    /** The lineup's first channel, where it is known: where a remembered channel that is gone gives way. */
    firstId: firstChannel?.id,
    /** Whether the lists hold the channel is not known yet, or they do not and their first channel is being read. */
    resolvingFirst: (listed === undefined && !around.isError) || (unlisted && first.isPending),
    /** The profile has channels to list. */
    hasLineup: held ? held.total > 0 : firstChannel !== undefined,
  };
}
