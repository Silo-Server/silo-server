import { useEffect, useState } from "react";

import type { AdminTvCollection } from "@/api/v2/adminTv";

import {
  ALL_COLLECTIONS,
  ALL_ORIGINS,
  LIVE_ORIGIN,
  NO_COLLECTION,
  SCHEDULED_ORIGIN,
} from "./ChannelListFilters";
import {
  channelFilter,
  type ChannelOrigin,
  type ChannelState,
  type CollectionFilter,
} from "./channelList";

/** How long typing rests before the search is sent. */
const SEARCH_WAIT_MS = 300;

/**
 * What a list of channels is narrowed to: the Channels page's, and the list a
 * collection is filled from. `controls` is what ChannelListFilters draws it
 * with, and `filter` what the server is asked. The collections and sources are
 * undefined until they are read.
 */
export function useChannelListFilter(
  collections: readonly Pick<AdminTvCollection, "id" | "name">[] | undefined,
  sources: readonly { id: string; name: string }[] | undefined,
  /** What the list shows until it is asked for something else. */
  initialState: ChannelState = "all",
) {
  const [typed, setTyped] = useState("");
  const [search, setSearch] = useState("");
  const [state, setState] = useState<ChannelState>(initialState);
  // The collection and the origin the list is narrowed to, by each menu's own value.
  const [collectionChoice, setCollectionChoice] = useState(ALL_COLLECTIONS);
  const [originChoice, setOriginChoice] = useState(ALL_ORIGINS);
  const [group, setGroup] = useState<string | null>(null);

  useEffect(() => {
    const timer = setTimeout(() => setSearch(typed.trim()), SEARCH_WAIT_MS);
    return () => clearTimeout(timer);
  }, [typed]);

  // A collection or a source deleted elsewhere while it was the filter: the
  // list shows everything again, and its menu says so.
  const shownCollection =
    collectionChoice === NO_COLLECTION ||
    collectionChoice === ALL_COLLECTIONS ||
    !collections ||
    collections.some((row) => row.id === collectionChoice)
      ? collectionChoice
      : ALL_COLLECTIONS;
  const shownOrigin =
    [ALL_ORIGINS, SCHEDULED_ORIGIN, LIVE_ORIGIN].includes(originChoice) ||
    !sources ||
    sources.some((row) => row.id === originChoice)
      ? originChoice
      : ALL_ORIGINS;
  const collection: CollectionFilter =
    shownCollection === NO_COLLECTION
      ? "none"
      : shownCollection === ALL_COLLECTIONS
        ? "all"
        : { id: shownCollection };
  const origin: ChannelOrigin =
    shownOrigin === SCHEDULED_ORIGIN
      ? "scheduled"
      : shownOrigin === LIVE_ORIGIN
        ? "live"
        : shownOrigin === ALL_ORIGINS
          ? "all"
          : { sourceId: shownOrigin };
  return {
    filter: channelFilter({ search, state, collection, origin, group }),
    origin,
    /** The search typed has been sent: what is asked for is what the box says. */
    searchSent: typed.trim() === search,
    /**
     * Shows the whole list as the page opens with it, and answers how to go back to what was asked
     * for. Opened on the shared numbers alone, the whole list is the channels turned on.
     */
    showWhole: () => {
      const was = { typed, search, state, collectionChoice, originChoice, group };
      const ask = (to: typeof was) => {
        setTyped(to.typed);
        setSearch(to.search);
        setState(to.state);
        setCollectionChoice(to.collectionChoice);
        setOriginChoice(to.originChoice);
        setGroup(to.group);
      };
      ask({
        typed: "",
        search: "",
        state: initialState === "shared" ? "on" : initialState,
        collectionChoice: ALL_COLLECTIONS,
        originChoice: ALL_ORIGINS,
        group: null,
      });
      return () => ask(was);
    },
    controls: {
      search: typed,
      onSearch: setTyped,
      state,
      onState: setState,
      collection: shownCollection,
      onCollection: setCollectionChoice,
      collections: collections ?? [],
      origin: shownOrigin,
      onOrigin: (next: string) => {
        setOriginChoice(next);
        // A group chosen under one source may not be in another.
        setGroup(null);
      },
      sources: sources ?? [],
      group,
      onGroup: setGroup,
    },
  };
}
