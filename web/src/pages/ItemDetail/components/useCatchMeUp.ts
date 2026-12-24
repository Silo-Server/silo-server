import { useCallback, useRef, useState } from "react";

import type { ItemDetail } from "@/api/types";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { useT } from "@/i18n";
import { formatEpisodeLabel } from "@/lib/episodeCardLabels";
import {
  requestRecap,
  useWatchCompanionCapability,
  useWatchCompanionRead,
  writerLost,
  type CompanionRead,
  type RecapSection,
} from "@/player/companion/useWatchCompanion";
import { formatTime } from "@/player/utils/formatTime";

/** The recaps a title page's "Catch me up" asks for, in the order the dialog shows them. */
const KINDS = ["so_far", "previously", "last_season"] as const;
export type CatchMeUpKind = (typeof KINDS)[number];

/** A section the dialog has something to say about: one that is neither empty nor off. */
export function hasRecap(section: RecapSection | undefined): section is RecapSection {
  return section !== undefined && section.state !== "empty" && section.state !== "off";
}

/**
 * "Catch me up" on the page of a series, a movie or an episode. The page reads where the
 * recaps of what Play would start stand, which asks for nothing and starts
 * nothing; the button shows only when that read has a recap to show. A tap
 * opens the dialog and, for each recap the server holds none of and is not
 * writing, asks for it once: the request names the version the page will play
 * (`fileId`, the page's selected version, which only the browser knows) and no
 * attempt or point, because the server keeps the profile's resume point. Any
 * other page (a season, a show's extra) reads nothing and has no button.
 */
export function useCatchMeUp(item: Pick<ItemDetail, "content_id" | "type">, fileId?: number) {
  const titlePage = item.type === "series" || item.type === "movie" || item.type === "episode";
  const capability = useWatchCompanionCapability(titlePage);
  const recaps = titlePage && capability.data?.recaps === true;
  const read = useWatchCompanionRead({
    contentId: item.content_id,
    fileId,
    titlePage: true,
    openLastSeason: false,
    enabled: recaps,
  });
  const { data, refetch } = read;
  const [open, setOpen] = useState(false);
  // The recaps whose request the server refused: their rows say so instead of "writing".
  const [refused, setRefused] = useState<ReadonlySet<CatchMeUpKind>>(new Set());
  // When the server accepted a request, by what it was asked for (`askedFor`).
  const [accepted, setAccepted] = useState<ReadonlyMap<string, number>>(new Map());
  const sending = useRef(new Set<CatchMeUpKind>());

  const tap = useCallback(() => {
    setOpen(true);
    if (!data) return;
    for (const kind of KINDS) {
      if (data[kind]?.state !== "not_started" || sending.current.has(kind)) continue;
      sending.current.add(kind);
      setRefused((current) => without(current, kind));
      const key = askedFor(data, kind);
      setAccepted((current) => {
        const next = new Map(current);
        next.delete(key);
        return next;
      });
      requestRecap({ contentId: item.content_id, fileId, kind })
        .then(
          async () => {
            const acceptedAt = Date.now();
            await refetch();
            setAccepted((current) => new Map(current).set(key, acceptedAt));
          },
          () => setRefused((current) => new Set(current).add(kind)),
        )
        .finally(() => sending.current.delete(kind));
    }
  }, [data, fileId, item.content_id, refetch]);

  // The recaps that will not be written: refused, or accepted and their writer then lost.
  const lost = KINDS.filter(
    (kind) =>
      data !== undefined &&
      writerLost(data[kind], read.dataUpdatedAt, accepted.get(askedFor(data, kind))),
  );

  return {
    /** The series, movie or episode whose page this is. */
    contentId: item.content_id,
    /** The version the page will play, which the recaps are for. */
    fileId,
    isMovie: item.type === "movie",
    isEpisode: item.type === "episode",
    /** True when the read says there is something to recap: the button shows. */
    available: recaps && data !== undefined && KINDS.some((kind) => hasRecap(data[kind])),
    read: data,
    refetch,
    open,
    setOpen,
    tap,
    refused: lost.length === 0 ? refused : new Set([...refused, ...lost]),
  };
}

/** What the title page's "Catch me up" holds; the dialog draws it. */
export type CatchMeUp = ReturnType<typeof useCatchMeUp>;

/**
 * The quiet line that offers the recap on the page, for a viewer who has been away from a title
 * they started; undefined for anyone else, who finds the recap in the More menu.
 */
export function useCatchUpLine({
  available,
  isMovie,
  isEpisode,
  read,
}: CatchMeUp): string | undefined {
  const t = useT();
  const suggested = available && read?.target?.catch_up_suggested ? read.target : undefined;
  // The page of an episode the viewer has not started can be ahead of where they are, and its
  // recap would tell what they have not seen.
  const target = isEpisode && !((suggested?.resume_seconds ?? 0) > 0) ? undefined : suggested;
  // Play's own episode, named by its code: the read gives its id and nothing else.
  const episode = useCatalogItemDetail(isMovie ? undefined : target?.content_id).data;
  if (!target) return undefined;
  if (isMovie) {
    return target.resume_seconds > 0
      ? t("web.detail.catchMeUp.offerMovie", { time: formatTime(target.resume_seconds) })
      : undefined;
  }
  if (episode?.season_number == null || episode.episode_number == null) return undefined;
  const code = formatEpisodeLabel({
    season_number: episode.season_number,
    episode_number: episode.episode_number,
    episode_labels: episode.episode_labels,
    air_date: episode.air_date,
  });
  return code ? t("web.detail.catchMeUp.offerEpisode", { code }) : undefined;
}

/**
 * Names a recap by the title Play starts, which watch state moves: what was accepted for one
 * episode says nothing about the next.
 */
function askedFor(read: CompanionRead, kind: CatchMeUpKind): string {
  return `${read.target?.content_id ?? ""}:${read.target?.file_id ?? ""}:${kind}`;
}

function without(set: ReadonlySet<CatchMeUpKind>, kind: CatchMeUpKind): ReadonlySet<CatchMeUpKind> {
  const next = new Set(set);
  next.delete(kind);
  return next;
}
