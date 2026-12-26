import { useMemo, useState } from "react";
import {
  useTVListCount,
  useTVChannelOnNow,
  useTVCollections,
  useTVProfileId,
} from "@/hooks/queries/tv";
import { useTVGroups } from "@/hooks/queries/tvGroups";
import { useT } from "@/i18n";
import { ALL_GROUP, FAVORITES_GROUP } from "@/lib/tv/channelGroups";
import { sameGroup } from "@/lib/tv/groups";
import { readListByGroup } from "@/lib/tv/guideView";

/** The key of a collection and of a source's own group in the list's groups. */
export const COLLECTION = "collection:";
export const SOURCE = "source:";

interface TrayGroup {
  key: string;
  kind: "all" | "favorites" | "collection" | "source";
  name: string;
  /** How many channels it holds; unknown until the server has said. */
  count: number | undefined;
}

export function useChannelTrayGroups(currentId: string, initialNumber?: string) {
  const t = useT();
  const profileId = useTVProfileId();
  const collections = useTVCollections();
  const sourceGroups = useTVGroups();
  const allTotal = useTVListCount({});
  const favoritesTotal = useTVListCount({ favoritesOnly: true });
  // The group the viewer chose here. Until they choose, a viewer who last
  // browsed by group has the playing channel's own group; anyone else has All.
  const [picked, setPicked] = useState<string | null>(null);
  const [byGroup] = useState(() => readListByGroup(profileId));
  const openOnGroup = byGroup && !initialNumber && picked === null;
  // The playing channel's own read, which the player already holds, says its group.
  const playing = useTVChannelOnNow(currentId, { enabled: openOnGroup });
  const playingGroup = openOnGroup ? playing.item?.channel.group : undefined;
  const wantedKey = picked ?? (playingGroup ? SOURCE + playingGroup : ALL_GROUP);
  const wantedSource = wantedKey.startsWith(SOURCE) ? wantedKey.slice(SOURCE.length) : undefined;
  // A group the lineup no longer has falls back to All.
  const listedSource = sourceGroups.data?.find((listed) => sameGroup(listed.name, wantedSource));
  const sourceName = sourceGroups.data && !listedSource ? undefined : wantedSource;

  const groups = useMemo(() => {
    const list: TrayGroup[] = [
      { key: ALL_GROUP, kind: "all", name: t("web.tv.guide.all"), count: allTotal.data },
      // Always there, so favorites are one step away even before the first one.
      {
        key: FAVORITES_GROUP,
        kind: "favorites",
        name: t("web.tv.guide.favorites"),
        count: favoritesTotal.data,
      },
      ...(collections.data ?? []).map(
        (collection): TrayGroup => ({
          key: COLLECTION + collection.id,
          kind: "collection",
          name: collection.name,
          count: collection.channel_count,
        }),
      ),
    ];
    // The source group chosen is one entry; the rest are behind "Groups".
    if (sourceName !== undefined)
      list.push({
        key: SOURCE + sourceName,
        kind: "source",
        name: sourceName,
        count: listedSource?.channel_count,
      });
    return list;
  }, [allTotal.data, collections.data, favoritesTotal.data, listedSource, sourceName, t]);
  // A group that went away (a hidden collection, a source group no longer listed) falls back to All.
  const groupKey = wantedSource !== undefined && sourceName === undefined ? ALL_GROUP : wantedKey;
  const group = groups.find((candidate) => candidate.key === groupKey) ?? groups[0]!;
  return {
    profileId,
    sourceGroups,
    group,
    groups,
    setPicked,
    sourceName,
    ready: !openOnGroup || playing.known || playing.isError,
  };
}
