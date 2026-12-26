import { useCallback, useEffect, useRef, useState } from "react";
import type { useGuideNotice } from "@/components/tv/useChannelActions";
import { useAddressParams } from "@/hooks/useAddressSearch";
import { useSetTVCollectionHidden, useTVCollections } from "@/hooks/queries/tv";
import { useT } from "@/i18n";
import {
  readGuideFilter,
  readGuideGroup,
  rememberGuideFilter,
  rememberGuideGroup,
} from "@/lib/tv/guideView";
import type { TVProgramKind } from "@/api/v2/tv";
import { toast } from "sonner";
import { PROGRAM_KINDS } from "@/lib/tv/programKind";
import { v2ErrorText } from "@/api/v2/request";

const FAVORITES_FILTER = "favorites";
const PERSONAL_FILTER = "mine";
// The Undo toast stays long enough to read and reach; Collections is the way
// back after it.
const UNDO_TOAST_MS = 10_000;

/** The address without the program the guide was opened at, nor the other keys named. */
export function withoutTarget(params: URLSearchParams, ...keys: string[]): URLSearchParams {
  const next = new URLSearchParams(params);
  for (const key of ["channel", "at", ...keys]) next.delete(key);
  return next;
}

/** Keep the active profile's collection, group and channel choices in sync with the address. */
export function useGuideFilters(
  profileId: string | null,
  includePersonal: boolean,
  notice: ReturnType<typeof useGuideNotice>,
) {
  const t = useT();
  const setCollectionHidden = useSetTVCollectionHidden();
  const [searchParams, setSearchParams] = useAddressParams();
  // The address as it is now, for a write that answers after the page moved
  // on: an updater handed to setSearchParams gets the address of the render
  // that made it.
  const addressNow = useRef(searchParams);
  useEffect(() => {
    addressNow.current = searchParams;
  }, [searchParams]);
  // An address that names any of the three is taken whole: none of what was kept is added to it.
  const addressHasFilter =
    searchParams.has("collection") || searchParams.has("show") || searchParams.has("group");
  // The collection or favorites the profile left the page on come back on a
  // plain visit, from the first render: the page never draws, or reads, every
  // channel first. An address that names a filter stands as it is, and is
  // not remembered: a link is not a choice.
  // A collection and a group are one pick. What was left when they were two
  // is read as the group: it narrowed the collection then, so it is the
  // narrower of the two, and the collection is let go (forgetCollection).
  const [restored] = useState(() => {
    if (addressHasFilter) return { filter: null, group: null, forgetCollection: false };
    const previous = readGuideFilter(profileId);
    const filter = previous && "personal" in previous && !includePersonal ? null : previous;
    const group = readGuideGroup(profileId);
    const forgetCollection = filter !== null && "collection" in filter && group !== null;
    return { filter: forgetCollection ? null : filter, group, forgetCollection };
  });
  const [kept, setKept] = useState(restored.filter);
  // The group the page was narrowed to comes back with them, or alone.
  const [keptGroup, setKeptGroup] = useState(restored.group);
  const group = (addressHasFilter ? searchParams.get("group")?.trim() : keptGroup) || undefined;
  const collections = useTVCollections();
  // A collection the profile is no longer offered is not put back.
  const keptGone =
    kept !== null &&
    "collection" in kept &&
    collections.data !== undefined &&
    !collections.data.some((collection) => collection.id === kept.collection);
  const pending =
    addressHasFilter || keptGone || (kept && "personal" in kept && !includePersonal) ? null : kept;
  const collectionParam = pending
    ? "collection" in pending
      ? pending.collection
      : null
    : searchParams.get("collection");
  const favoritesOnly = pending
    ? "favorites" in pending
    : searchParams.get("show") === FAVORITES_FILTER;
  const personalOnly =
    includePersonal &&
    !group &&
    (pending ? "personal" in pending : searchParams.get("show") === PERSONAL_FILTER);
  // An address that names a collection and a group is read as the group, as
  // what was left is (restored above).
  const collectionId =
    favoritesOnly || personalOnly || group ? undefined : (collectionParam ?? undefined);
  const groupOverCollection = group !== undefined && searchParams.has("collection");

  // A collection the profile is no longer offered cannot filter anything.
  const collectionGone =
    collectionId !== undefined &&
    collections.data !== undefined &&
    !collections.data.some((collection) => collection.id === collectionId);
  // The address catches up with the filter that was put back, so it can be
  // copied and reloaded; what is drawn does not change when it does.
  const pendingGroup = addressHasFilter ? null : keptGroup;
  useEffect(() => {
    if (!pending && !pendingGroup) return;
    setSearchParams((previous) => {
      if (previous.has("collection") || previous.has("show") || previous.has("group"))
        return previous;
      const next = new URLSearchParams(previous);
      if (pending && "favorites" in pending) next.set("show", FAVORITES_FILTER);
      else if (pending && "personal" in pending) next.set("show", PERSONAL_FILTER);
      else if (pending) next.set("collection", pending.collection);
      if (pendingGroup) next.set("group", pendingGroup);
      return next;
    });
  }, [pending, pendingGroup, setSearchParams]);
  useEffect(() => {
    if (restored.forgetCollection) rememberGuideFilter(profileId, null);
  }, [profileId, restored.forgetCollection]);
  useEffect(() => {
    if (!groupOverCollection) return;
    setSearchParams((previous) => {
      const next = new URLSearchParams(previous);
      next.delete("collection");
      return next;
    });
  }, [groupOverCollection, setSearchParams]);
  useEffect(() => {
    if (!collectionGone) return;
    // A collection that is gone is not brought back next time either.
    const remembered = readGuideFilter(profileId);
    if (remembered && "collection" in remembered && remembered.collection === collectionId)
      rememberGuideFilter(profileId, null);
    setSearchParams((previous) => {
      const next = new URLSearchParams(previous);
      next.delete("collection");
      return next;
    });
  }, [collectionGone, collectionId, profileId, setSearchParams]);

  const setFilter = useCallback(
    // `everyGroup` drops the group as well: "All" is every channel. A
    // collection drops it too: collections and groups are picked in one
    // control, one or the other.
    (next: {
      collection?: string;
      favorites?: boolean;
      personal?: boolean;
      everyGroup?: boolean;
      clearSearch?: boolean;
    }) => {
      setKept(null);
      const dropGroup = next.everyGroup || next.personal || next.collection !== undefined;
      if (dropGroup) {
        setKeptGroup(null);
        rememberGuideGroup(profileId, null);
      }
      rememberGuideFilter(
        profileId,
        next.favorites
          ? { favorites: true }
          : next.personal
            ? { personal: true }
            : next.collection
              ? { collection: next.collection }
              : null,
      );
      setSearchParams((previous) => {
        const params = withoutTarget(previous);
        params.delete("collection");
        params.delete("show");
        if (dropGroup) params.delete("group");
        // "All" is every channel, whatever is on.
        if (next.everyGroup) params.delete("type");
        // A group put back from memory and not yet in the address goes with the choice.
        else if (!dropGroup && pendingGroup && !params.has("group"))
          params.set("group", pendingGroup);
        if (next.clearSearch) params.delete("q");
        if (next.favorites) params.set("show", FAVORITES_FILTER);
        else if (next.personal) params.set("show", PERSONAL_FILTER);
        else if (next.collection) params.set("collection", next.collection);
        return params;
      });
    },
    [pendingGroup, profileId, setSearchParams],
  );

  const activeCollection = collections.data?.find((collection) => collection.id === collectionId);
  const hideActiveCollection = () => {
    if (!activeCollection) return;
    const { id, name } = activeCollection;
    // The filter goes first: a read for a collection that was just hidden
    // answers "not found". It comes back if the write fails.
    setFilter({});
    setCollectionHidden.mutate(
      { collectionId: id, hidden: true },
      {
        onSuccess: () => {
          notice.show(
            toast.success(t("web.tv.collections.hiddenToast", { name }), {
              description: t("web.tv.collections.hiddenToastHint"),
              duration: UNDO_TOAST_MS,
              action: {
                label: t("web.tv.collections.undo"),
                onClick: () =>
                  notice.active.current &&
                  setCollectionHidden.mutate(
                    { collectionId: id, hidden: false },
                    {
                      onError: () => toast.error(t("web.tv.collections.undoFailed", { name })),
                    },
                  ),
              },
            }),
          );
        },
        onError: (error) => {
          // Unless the viewer has picked another filter, or a group,
          // meanwhile: read from the address as it is now, as this answer
          // comes after the render that sent it. The collection is still
          // there to come back to next time, too.
          const now = addressNow.current;
          if (!now.has("collection") && !now.has("show") && !now.has("group")) {
            const params = new URLSearchParams(now);
            params.set("collection", id);
            setSearchParams(params);
          }
          if (readGuideFilter(profileId) === null && readGuideGroup(profileId) === null)
            rememberGuideFilter(profileId, { collection: id });
          toast.error(v2ErrorText(error, t("web.tv.collections.saveFailed")));
        },
      },
    );
  };

  // A group, by the name the server lists it under: with favorites it shows
  // the channels in both. Collections and groups are picked in one control,
  // so a group takes the place of a collection. The address holds it, and
  // the profile's memory; the views read that group's channels from the server.
  const chooseGroup = (next: string | null) => {
    // What was put back from memory is done with: the choice stands from here.
    setKeptGroup(null);
    rememberGuideGroup(profileId, next);
    if (
      next &&
      (personalOnly || collectionId !== undefined || (pending && "collection" in pending))
    ) {
      setKept(null);
      rememberGuideFilter(profileId, null);
    }
    setSearchParams((previous) => {
      const params = withoutTarget(previous);
      if (next) {
        params.set("group", next);
        if (params.get("show") === PERSONAL_FILTER) params.delete("show");
        params.delete("collection");
      } else params.delete("group");
      // Favorites, or a collection when no group is picked, put back from
      // memory and not yet in the address goes with it, or the address
      // would name the group alone.
      if (pending && !params.has("collection") && !params.has("show")) {
        if ("favorites" in pending) params.set("show", FAVORITES_FILTER);
        else if (!next && "collection" in pending) params.set("collection", pending.collection);
        else if (!next && "personal" in pending) params.set("show", PERSONAL_FILTER);
      }
      return params;
    });
  };
  // A group from the one control, or its "All channels": with a collection
  // picked, that is every channel, so the collection goes too.
  const choosePick = (next: string | null) => {
    if (next === null && (personalOnly || collectionId !== undefined))
      setFilter({ everyGroup: true });
    else chooseGroup(next);
  };
  // The kind of program on now, held by the address alone: a passing choice,
  // not one a viewer comes back to tomorrow.
  const kindParam = searchParams.get("type");
  const kind = PROGRAM_KINDS.find((candidate) => candidate === kindParam);
  const chooseKind = (next: TVProgramKind | undefined) =>
    setSearchParams((previous) => {
      const params = withoutTarget(previous);
      if (next) params.set("type", next);
      else params.delete("type");
      return params;
    });

  return {
    searchParams,
    setSearchParams,
    collectionId,
    favoritesOnly,
    personalOnly,
    group,
    collections,
    setFilter,
    activeCollection,
    hideActiveCollection,
    hidingCollection: setCollectionHidden.isPending,
    chooseGroup,
    choosePick,
    kind,
    chooseKind,
  };
}
