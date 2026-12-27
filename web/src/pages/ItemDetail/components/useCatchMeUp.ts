import { useCallback, useEffect, useRef, useState } from "react";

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
 * attempt or point, because the server keeps the profile's resume point. While
 * the dialog is open, a recap asked for that moves to another language, because
 * the server could not read the subtitles it meant to use, is asked for again. Any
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
  // The requests the server refused, by what they asked for (`askedFor`): their rows say so
  // instead of "writing", until the recap moves to another language.
  const [refused, setRefused] = useState<ReadonlySet<string>>(new Set());
  // When the server accepted a request, by what it was asked for.
  const [accepted, setAccepted] = useState<ReadonlyMap<string, number>>(new Map());
  const sending = useRef(new Set<CatchMeUpKind>());
  // Counts the requests answered, so a language that changed while one was out is asked for after it.
  const [answered, setAnswered] = useState(0);

  // The title each kind was last asked for, and the languages it was asked for in since.
  const asked = useRef(new Map<CatchMeUpKind, { target: string; languages: Set<string> }>());

  const ask = useCallback(
    (kind: CatchMeUpKind) => {
      if (data?.[kind]?.state !== "not_started" || sending.current.has(kind)) return false;
      sending.current.add(kind);
      const target = targetOf(data);
      const last = asked.current.get(kind);
      const languages = last?.target === target ? last.languages : new Set<string>();
      asked.current.set(kind, { target, languages: languages.add(data[kind].language ?? "") });
      const key = askedFor(data, kind);
      requestRecap({ contentId: item.content_id, fileId, kind })
        .then(
          async () => {
            const acceptedAt = Date.now();
            await refetch();
            setAccepted((current) => new Map(current).set(key, acceptedAt));
          },
          () => setRefused((current) => new Set(current).add(key)),
        )
        .finally(() => {
          sending.current.delete(kind);
          setAnswered((count) => count + 1);
        });
      return true;
    },
    [data, fileId, item.content_id, refetch],
  );

  const tap = useCallback(() => {
    setOpen(true);
    if (!data) return;
    for (const kind of KINDS) {
      if (!ask(kind)) continue;
      // A tap asks again for a recap that was refused or lost, so its row says "writing" until answered.
      const key = askedFor(data, kind);
      setRefused((current) => {
        const next = new Set(current);
        next.delete(key);
        return next;
      });
      setAccepted((current) => {
        const next = new Map(current);
        next.delete(key);
        return next;
      });
    }
  }, [ask, data]);

  useEffect(() => {
    if (!open || !data) return;
    for (const kind of KINDS) {
      const last = asked.current.get(kind);
      if (last?.target === targetOf(data) && !last.languages.has(data[kind]?.language ?? "")) {
        ask(kind);
      }
    }
  }, [answered, ask, data, open]);

  // The recaps that will not be written: refused, or accepted and their writer then lost.
  const unwritable = KINDS.filter((kind) => {
    if (!data) return false;
    const key = askedFor(data, kind);
    return refused.has(key) || writerLost(data[kind], read.dataUpdatedAt, accepted.get(key));
  });

  return {
    /** The series, movie or episode whose page this is. */
    contentId: item.content_id,
    /** The version the page will play, which the recaps are for. */
    fileId,
    isMovie: item.type === "movie",
    /** True when the read says there is something to recap: the button shows. */
    available: recaps && data !== undefined && KINDS.some((kind) => hasRecap(data[kind])),
    read: data,
    refetch,
    open,
    setOpen,
    tap,
    refused: new Set(unwritable),
  };
}

/** What the title page's "Catch me up" holds; the dialog draws it. */
export type CatchMeUp = ReturnType<typeof useCatchMeUp>;

/**
 * The quiet line that offers the recap on the page, for a viewer who has been away from a title
 * they started; undefined for anyone else, who finds the recap in the More menu.
 */
export function useCatchUpLine({ available, isMovie, read }: CatchMeUp): string | undefined {
  const t = useT();
  const target = available && read?.target?.catch_up_suggested ? read.target : undefined;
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
 * Names the title Play starts, which watch state moves: what was accepted for one episode says
 * nothing about the next.
 */
function targetOf(read: CompanionRead): string {
  return `${read.target?.content_id ?? ""}:${read.target?.file_id ?? ""}`;
}

/** Names one recap: the title it is for, its kind and the language it is written in. */
function askedFor(read: CompanionRead, kind: CatchMeUpKind): string {
  return `${targetOf(read)}:${kind}:${read[kind]?.language ?? ""}`;
}
