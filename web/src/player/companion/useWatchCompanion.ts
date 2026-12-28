import { useSyncExternalStore } from "react";
import {
  keepPreviousData,
  useInfiniteQuery,
  useQuery,
  type QueryClient,
} from "@tanstack/react-query";

import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import {
  isTransientV2Error,
  v2,
  V2ProblemError,
  v2RetryDelayMs,
  type V2Result,
} from "@/api/v2/request";
import { watchCompanionKeys } from "@/hooks/queries/keys";
import { getAppLocale, subscribeAppLocale } from "@/lib/appLocale";

/** How often a read waits before asking again while the server builds the file's subtitles or a recap. */
const PREPARING_POLL_MS = 3_000;

/**
 * Whether a read that waits for the server asks again. A refusal that will not pass (the title is
 * gone, or the viewer may no longer play it) ends the wait: the answer before it stays in the
 * cache and would otherwise be polled for good.
 */
function pollWhilePreparing(preparing: boolean, error: unknown): number | false {
  const refused = error instanceof V2ProblemError && !isTransientV2Error(error);
  return preparing && !refused ? PREPARING_POLL_MS : false;
}

/** How many more times a recap request is sent after a busy or failed answer. */
const RECAP_RETRIES = 2;

/**
 * The interface language as the tag the server translates recaps into: the
 * shipped language, or the pseudo-locale's own tag (which the server leaves
 * untranslated). The formatter's locale is not that tag: Arabic carries a
 * numbering system in it.
 */
function interfaceLanguage(): string {
  return getAppLocale().catalog;
}

function useInterfaceLanguage(): string {
  return useSyncExternalStore(subscribeAppLocale, interfaceLanguage, interfaceLanguage);
}

/**
 * The cache key of getWatchCompanionCapability. The player, the library editor
 * card and the writes that change the answer (an AI setting save, a provider
 * write) all name it, so a write can drop the cached answer before any screen
 * reads it.
 */
export const WATCH_COMPANION_CAPABILITY_KEY = ["watch-companion", "capability"] as const;

/**
 * The reset a settings save owes the capability. Its `state` follows the
 * server's Watch Companion switch. Its `recaps` and
 * `text_provider` follow the AI settings, and the library editor's consent text
 * reads them, so no screen may show a value from before such a save.
 */
export function resetCompanionCapabilityAfter(queryClient: QueryClient, keys: readonly string[]) {
  return keys.some((key) => key.startsWith("ai.") || key.startsWith("watch_companion."))
    ? [queryClient.resetQueries({ queryKey: WATCH_COMPANION_CAPABILITY_KEY })]
    : [];
}

/**
 * getWatchCompanionCapability: whether the server offers the companion. The
 * library editor card reads it through this hook, so the player and the editor
 * share one answer.
 */
export function useWatchCompanionCapability(enabled: boolean) {
  return useQuery({
    queryKey: WATCH_COMPANION_CAPABILITY_KEY,
    queryFn: ({ signal }) => v2("GET /api/v2/capabilities/watch-companion", { signal }),
    staleTime: 60_000,
    enabled,
  });
}

export interface JustSaidRead {
  /** The movie or episode playing (the `{id}` of /watch/{id}). */
  contentId: string;
  /** The file playing. */
  fileId: number;
  /** The playhead the lines end before, in whole seconds from the start of the video. */
  at: number;
  /** The active subtitle track's language; absent reads the profile's subtitle language. */
  language: string | undefined;
}

/**
 * getWatchDialogueLines: the last lines said before `at`. It reads while the
 * server builds the file's subtitles, and stops once they are ready or failed.
 */
export function useJustSaid({ contentId, fileId, at, language }: JustSaidRead, enabled = true) {
  return useQuery({
    enabled,
    queryKey: [...watchCompanionKeys.justSaid(), contentId, fileId, at, language ?? null],
    queryFn: ({ signal }) =>
      v2("GET /api/v2/watch/{id}/dialogue/lines", {
        path: { id: contentId },
        query: { file_id: String(fileId), at, language },
        signal,
      }),
    retry: (failures, error) => failures < 2 && isTransientV2Error(error),
    retryDelay: (attempt, error) => v2RetryDelayMs(error, Math.min(1000 * 2 ** attempt, 30_000)),
    refetchInterval: (query) =>
      pollWhilePreparing(query.state.data?.state === "preparing", query.state.error),
  });
}

/** What getWatchCompanion answers: the recap sections of the file playing. */
export type CompanionRead = V2Result<"GET /api/v2/watch/{id}/companion">;

/** One recap section: Previously on, or Last season. */
export type RecapSection = CompanionRead["previously"];

/** One bullet of a recap. */
export type RecapBullet = NonNullable<RecapSection["bullets"]>[number];

export interface CompanionReadKey {
  /** The movie or episode playing, or the series or movie of a title page (the `{id}` of /watch/{id}). */
  contentId: string;
  /** The file playing, or on a title page (`titlePage`) the version the page will play. Absent on a title page that names none: the server then answers for the file Play starts. */
  fileId?: number;
  /** True on a title page: `fileId` names the version the page will play, not a file already playing. */
  titlePage?: boolean;
  /** True to ask for the bullets of the Last season section too. */
  openLastSeason: boolean;
  /** The paused point, in whole seconds from the start of the video: the read then holds So far for it. */
  at?: number;
  /** True shows every recap as written, with no translation. */
  original?: boolean;
  /** False holds the read back, as the closed Last season group does. */
  enabled?: boolean;
  /**
   * True reads again whenever the read starts, however fresh the cached answer is. The caller then
   * tells a cached answer from an earlier visit from this one with `isFetchedAfterMount`.
   */
  revalidate?: boolean;
}

/**
 * getWatchCompanion: where the recaps of the file playing stand. It is a read:
 * it starts no work. It reads again while a recap or its translation is being
 * written. It reports the interface language, so a recap written in another
 * language reads translated into it once the translation is stored.
 */
export function useWatchCompanionRead({
  contentId,
  fileId,
  titlePage = false,
  openLastSeason,
  at,
  original = false,
  enabled = true,
  revalidate = false,
}: CompanionReadKey) {
  const appLanguage = useInterfaceLanguage();
  return useQuery({
    // One read per paused point: a reply holds the point it was asked for, so a
    // late reply for an earlier pause lands under that pause's key and shows nowhere.
    queryKey: [
      ...watchCompanionKeys.reads(),
      contentId,
      fileId ?? null,
      titlePage,
      openLastSeason,
      appLanguage,
      original,
      ...(at === undefined ? [] : [at]),
    ],
    queryFn: ({ signal }) =>
      v2("GET /api/v2/watch/{id}/companion", {
        path: { id: contentId },
        query: {
          file_id: fileId === undefined ? undefined : String(fileId),
          title_page: titlePage ? true : undefined,
          open: openLastSeason ? "last_season" : undefined,
          at: at === undefined ? undefined : String(at),
          app_language: appLanguage,
          original: original ? true : undefined,
        },
        signal,
      }),
    enabled,
    // An explicit `staleTime: undefined` would replace the client's default, so it is set only here.
    ...(revalidate ? { staleTime: 0 } : {}),
    retry: (failures, error) => failures < 2 && isTransientV2Error(error),
    retryDelay: (attempt, error) => v2RetryDelayMs(error, Math.min(1000 * 2 ** attempt, 30_000)),
    refetchInterval: (query) => {
      const data = query.state.data;
      const preparing = [data?.previously, data?.last_season, data?.so_far].some(
        (section) => section?.state === "preparing" || section?.translation?.state === "preparing",
      );
      return pollWhilePreparing(preparing, query.state.error);
    },
  });
}

/**
 * True when a recap's writer is gone: the server accepted a request for it at `acceptedAt`, and a
 * read fetched since (`readAt`) still says nothing is being written, as after a node stopped or
 * its lease ran out. It is not asked for again, so it reads as failed. A caller records
 * `acceptedAt` once it has read again, so that an answer from before the request never counts.
 */
export function writerLost(
  section: Pick<RecapSection, "state"> | undefined,
  readAt: number,
  acceptedAt: number | undefined,
): boolean {
  return section?.state === "not_started" && acceptedAt !== undefined && readAt >= acceptedAt;
}

/** Which recap a start-of-play request asks for. */
export type RecapKind = "previously" | "last_season";

export type RecapRequest = {
  /** The movie or episode playing. */
  contentId: string;
  /** The file playing. */
  fileId: number;
  /** The playback attempt the viewer is playing in. */
  attemptId: string;
} & (
  | { kind: RecapKind }
  /** "So far" names the paused point: seconds from the start of the video, near the attempt's last accepted report. */
  | { kind: "so_far"; atSeconds: number }
);

/**
 * A title page's request. It names no attempt and no point: the server writes
 * the recap for the version the page will play and, for "So far", the profile's
 * resume point in it, and refuses a request that names an attempt or a point.
 * The version is the page's selected one, which only the browser knows; a
 * request that names none gets the version Play starts.
 */
export interface TitleRecapRequest {
  /** The series or movie whose title page asks. */
  contentId: string;
  /** The version the page will play. */
  fileId?: number;
  kind: RecapKind | "so_far" | "episode";
  /** With `episode`: the episode to translate into the interface language. */
  episodeId?: string;
}

/**
 * requestWatchCompanionRecap: asks the server to write a recap, or returns the
 * stored one; for a ready recap in another language than the interface's, it
 * starts the translation. The request reports the interface language. A busy
 * server or a lost connection is sent again, after the server's Retry-After
 * when it gave one; any other refusal (the attempt is not the viewer's, say)
 * is final and is thrown at once. A wait that outlives a profile switch is not sent again.
 */
export async function requestRecap(
  request: RecapRequest | TitleRecapRequest,
): Promise<RecapSection> {
  const { contentId, kind } = request;
  const asking = captureProfileRequestContext();
  const body =
    "attemptId" in request
      ? {
          file_id: String(request.fileId),
          kind,
          playback_attempt_id: request.attemptId,
          app_language: interfaceLanguage(),
          ...(request.kind === "so_far" ? { at_seconds: request.atSeconds } : {}),
        }
      : {
          kind,
          app_language: interfaceLanguage(),
          ...(request.fileId === undefined ? {} : { file_id: String(request.fileId) }),
          ...(request.episodeId === undefined ? {} : { episode_id: request.episodeId }),
        };
  for (let attempt = 0; ; attempt++) {
    try {
      return await v2("POST /api/v2/watch/{id}/companion/recaps", {
        path: { id: contentId },
        body,
      });
    } catch (error) {
      if (attempt >= RECAP_RETRIES || !isTransientV2Error(error)) throw error;
      const delay = v2RetryDelayMs(error, 1000 * 2 ** attempt);
      await new Promise<void>((resolve) => setTimeout(resolve, delay));
      // The wait can be half a minute. After a profile switch a retry would ask, and spend, in the
      // name of a viewer who asked for nothing.
      if (asking && !isCapturedProfileAuthorityActive(asking)) throw error;
    }
  }
}

export interface EarlierKey {
  /** The movie or episode playing. */
  contentId: string;
  /** The file playing. */
  fileId: number;
}

/** One episode the timeline can open: what happened in it, or its description. */
export type RecappedEpisode = V2Result<"GET /api/v2/watch/{id}/companion/earlier">["items"][number];

/**
 * listWatchCompanionEarlier with `recapped`: the episodes "Previously on" covers, newest first,
 * each with everything the server noted in it. It starts no work, and reads again while the
 * translation of an opened episode is being written.
 */
export function useRecappedEpisodes(
  contentId: string,
  fileId: string | undefined,
  { ready, original }: { ready: boolean; original: boolean },
) {
  const appLanguage = useInterfaceLanguage();
  return useQuery({
    queryKey: [
      ...watchCompanionKeys.earlier(),
      "recapped",
      contentId,
      fileId ?? null,
      appLanguage,
      original,
    ],
    queryFn: ({ signal }) =>
      v2("GET /api/v2/watch/{id}/companion/earlier", {
        path: { id: contentId },
        query: {
          file_id: fileId ?? "",
          recapped: true,
          app_language: appLanguage,
          original: original ? true : undefined,
        },
        signal,
      }),
    enabled: ready && fileId !== undefined,
    // The text stays on screen while the originals, or a translation, are read.
    placeholderData: keepPreviousData,
    refetchInterval: (query) =>
      pollWhilePreparing(
        query.state.data?.items.some((item) => item.translation?.state === "preparing") === true,
        query.state.error,
      ),
  });
}

/**
 * listWatchCompanionEarlier: the episodes before the recap's window, a page of
 * six at a time, from what the server has stored. It starts no work.
 */
export function useWatchCompanionEarlier({ contentId, fileId }: EarlierKey) {
  return useInfiniteQuery({
    queryKey: [...watchCompanionKeys.earlier(), contentId, fileId],
    initialPageParam: undefined as string | undefined,
    queryFn: ({ pageParam, signal }) =>
      v2("GET /api/v2/watch/{id}/companion/earlier", {
        path: { id: contentId },
        query: { file_id: String(fileId), cursor: pageParam },
        signal,
      }),
    getNextPageParam: (page) => (page.page?.has_more ? page.page.next_cursor : undefined),
  });
}
