import { usePartyPlaybackGuard } from "@/pages/watchtogether/hooks/usePartyPlaybackGuard";
import {
  LiveRoomContext,
  useLiveRoomPresence,
} from "@/pages/watchtogether/hooks/useLiveRoomPresence";
import { useRootHeightProperty } from "@/hooks/useRootHeightProperty";
import { indexOfEpisodeRow } from "@/lib/episodeRange";
import {
  airDateWithTitle,
  episodeAirDateLabel,
  episodeName,
  episodeOwnTitle,
} from "@/lib/episodeCardLabels";
import {
  consumeAutomaticStart,
  expectAutomaticStart,
  recordAutoAdvance,
  resetStillWatchingStreak,
} from "@/player/stillWatching";
import { useSeekPreferences } from "@/hooks/queries/seekPreferences";
import {
  Suspense,
  useCallback,
  useContext,
  useEffect,
  useLayoutEffect,
  useMemo,
  useReducer,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { flushSync } from "react-dom";
import { useQueryClient } from "@tanstack/react-query";
import { Pause, PictureInPicture2, Play, SkipBack, SkipForward, Tv, X } from "lucide-react";
import { useLocation } from "react-router";
import type { ItemDetail, WatchDetail } from "@/api/types";
import { isNotFoundProblem } from "@/api/v2/request";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { Button } from "@/components/ui/button";
import { Slider } from "@/components/ui/slider";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { codeNumber, lazyWithExtraMessages, numberText, useT, type Translate } from "@/i18n";
import { fetchCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { useContinueWatching } from "@/hooks/queries/progress";
import {
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSettingsCapabilities,
} from "@/hooks/queries/settingValues";
import { SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { useWatchDetail } from "@/hooks/queries/items";
import { catalogKeys } from "@/hooks/queries/keys";
import { applyPlaybackProgressToCache } from "@/hooks/queries/playbackProgressCache";
import {
  invalidatePlaybackSurfaceQueries,
  refreshPlaybackSurfaceQueries,
} from "@/hooks/queries/playbackSurfaceRefresh";
import { useAuth } from "@/hooks/useAuth";
import { lastBufferingMode, rememberBufferingMode } from "@/player/buffering-mode-memory";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import { WatchIssueReport } from "./WatchIssueReport";
import type { BufferingMode } from "@/player/buffering-quality";
import type {
  EpisodeRef,
  IntroSkipMode,
  PlaybackExitState,
  PlaybackStartTrigger,
  PlayerPictureInPictureChange,
  PlayerPlaybackStateChange,
} from "@/player/types";
import { useSeriesEpisodes } from "@/player/hooks/useSeriesEpisodes";
import { formatTime } from "@/player/utils/formatTime";
import { PlaybackConfigProvider } from "./PlaybackConfigProvider";
import { PlaybackFullscreenRoot } from "./PlaybackFullscreenRoot";
import { WatchPlaybackControllerContext } from "./watchPlaybackContext";
import type { WatchPlaybackControllerValue } from "./watchPlaybackContext";
import type { WatchPlaybackTransportControls } from "./watchPlaybackReducer";
import { createEmptyPlaybackState, watchPlaybackReducer } from "./watchPlaybackReducer";
import {
  createWatchPlaybackSnapshotStore,
  useWatchPlaybackSnapshot,
  WatchPlaybackSnapshotStoreContext,
  type WatchPlaybackSnapshot,
} from "./watchPlaybackSnapshotStore";
import {
  buildWatchHref,
  buildWatchItemHref,
  buildWatchPageProps,
  createWatchRouteRequest,
  type WatchPlaybackStartInput,
  type WatchRouteRequest,
} from "@/pages/watchRouteHelpers";
import { canEditMarkers as canEditMarkersForUser } from "@/lib/permissions";
import { markPlaybackIntent } from "@/player/first-frame";
import { mayPlayAPart, multipartItemPosition } from "@/player/utils/multipartTimeline";
import { usePlaybackNetworkTier } from "@/hooks/queries/qualityPreference";
import { isInNextUpPromptWindow, resolveNextUp } from "./nextUpPrompt";
import { playbackQualitySettings } from "./playbackQualitySettings";
import { buildProvisionalWatchDetail } from "./provisionalWatchDetail";

const importWatchPage = () => import("@/player/components/WatchPage");
const WatchPage = lazyWithExtraMessages(() =>
  importWatchPage().then((module) => ({ default: module.WatchPage })),
);

// The post-roll screen only appears at the end of an episode, so keep it out of
// the launch bundle. The host fetches it once an episode is playing, well before
// post-roll can begin.
const importPlayingNextScreen = () => import("@/player/components/PlayingNextScreen");
const PlayingNextScreen = lazyWithExtraMessages(() =>
  importPlayingNextScreen().then((module) => ({ default: module.PlayingNextScreen })),
);

// A shuffle's post-roll wraps the same screen; it loads only during shuffles.
const importShufflePlayingNext = () => import("./ShufflePlayingNext");
const ShufflePlayingNext = lazyWithExtraMessages(importShufflePlayingNext);

let playingNextScreenPrefetched = false;
let shufflePlayingNextPrefetched = false;

function prefetchPlayingNextScreen(shuffled: boolean) {
  // Nothing to report here: post-roll imports the chunk again when it renders,
  // and its error boundary handles a failure.
  if (!playingNextScreenPrefetched) {
    playingNextScreenPrefetched = true;
    importPlayingNextScreen().catch(() => undefined);
  }
  if (shuffled && !shufflePlayingNextPrefetched) {
    shufflePlayingNextPrefetched = true;
    importShufflePlayingNext().catch(() => undefined);
  }
}

function normalizeWatchPlaybackRequest(
  input: WatchPlaybackStartInput | WatchRouteRequest,
): WatchRouteRequest {
  return "requestKey" in input ? input : createWatchRouteRequest(input);
}

function buildPlaybackSubtitle(
  t: Translate,
  request: WatchRouteRequest,
  item?: {
    title: string;
    year?: number;
    series_title?: string;
    season_number?: number;
    episode_number?: number;
    episode_labels?: string;
    air_date?: string | null;
  },
) {
  if (!item) {
    return undefined;
  }

  const ownTitle = episodeOwnTitle(item.episode_number, item.title);
  const airDateLabel = item.series_title
    ? episodeAirDateLabel(item.episode_labels, item.air_date)
    : null;
  if (airDateLabel) {
    return airDateWithTitle(airDateLabel, ownTitle);
  }

  if (item.series_title && item.season_number != null && item.episode_number != null) {
    const code = {
      season: codeNumber(item.season_number),
      episode: codeNumber(item.episode_number),
    };
    return ownTitle
      ? t("web.player.episode.codeWithTitle", { ...code, title: ownTitle })
      : t("web.player.episode.code", code);
  }

  if (item.year) {
    return numberText(item.year);
  }

  if (request.libraryId != null) {
    return t("web.player.bar.library", { id: request.libraryId });
  }

  return undefined;
}

/**
 * Whether playback of fileId (or, with none chosen, of the first part) has a
 * later part still to play.
 */
function hasLaterPart(item: WatchDetail | undefined, fileId?: number): boolean {
  if (fileId) return findNextPlaybackPartFileId(item, fileId) != null;
  return (item?.playback_variants ?? []).some((variant) => (variant.parts?.length ?? 0) > 1);
}

function findNextPlaybackPartFileId(
  item: WatchDetail | undefined,
  currentFileId?: number | null,
): number | null {
  if (!item?.playback_variants?.length || !currentFileId) {
    return null;
  }

  for (const variant of item.playback_variants) {
    const parts = [...(variant.parts ?? [])].sort((a, b) => a.part_index - b.part_index);
    const currentPartIndex = parts.findIndex((part) =>
      (part.versions ?? []).some((version) => version.file_id === currentFileId),
    );
    if (currentPartIndex === -1) {
      continue;
    }

    const nextPart = parts[currentPartIndex + 1];
    if (!nextPart) {
      return null;
    }
    if (nextPart.default_file_id != null) {
      return nextPart.default_file_id;
    }
    return nextPart.versions?.[0]?.file_id ?? null;
  }

  return null;
}

function buildPlaybackReturnHref(request: WatchRouteRequest): string {
  return request.returnHref ?? buildWatchItemHref(request);
}

/**
 * Where the player goes when it leaves a Watch Together room, and the state
 * that stops the room page from auto-entering the player again. Every exit
 * path from the room (Exit, the video ending, episode navigation) must use
 * it: a room that is still `playing` re-launches the player on a fresh room
 * page mount, and a file that has just ended then ends again at once.
 */
function buildRoomReturnNavigation(request: WatchRouteRequest) {
  return {
    href: `/rooms/${request.roomId}?room_token=${request.roomToken}`,
    state: {
      suppressAutoStartSelection: {
        contentId: request.contentId,
        fileId: request.fileId,
        libraryId: request.libraryId,
      },
    },
  };
}

function buildWatchLocationState(request: WatchRouteRequest) {
  if (
    request.returnHref == null &&
    request.audioTrackIndex == null &&
    request.prePlaySubtitleMode == null &&
    request.prePlaySubtitleSelection == null &&
    !request.versionPicked
  ) {
    return undefined;
  }

  return {
    watchReturnHref: request.returnHref,
    audioTrackIndex: request.audioTrackIndex,
    prePlaySubtitleMode: request.prePlaySubtitleMode,
    prePlaySubtitleSelection: request.prePlaySubtitleSelection ?? null,
    versionPicked: request.versionPicked,
  };
}

/**
 * `sameCover` is for a play that started from a line: the stages after this one
 * show the player's black cover with its spinner, so this one does too, and the
 * viewer sees one loading view, not three. It is drawn here, not with
 * PlayerLoadingCover, which would load the player's stylesheet on every page.
 */
function PlaybackPreparingScreen({ sameCover = false }: { sameCover?: boolean }) {
  const t = useT();
  if (sameCover) {
    return (
      <div
        role="status"
        aria-label={t("web.player.watch.preparing")}
        className="fixed inset-0 z-50 flex items-center justify-center bg-black"
      >
        <div className="size-9 animate-spin rounded-full border-3 border-white/20 border-t-white" />
      </div>
    );
  }
  return (
    <div
      className="bg-background fixed inset-0 z-50 flex items-center justify-center px-6"
      role="status"
      aria-live="polite"
    >
      <div className="surface-panel-subtle animate-in fade-in flex min-w-[260px] flex-col items-center gap-4 rounded-[1.8rem] px-8 py-7 text-center duration-300">
        <div className="h-8 w-8 animate-spin rounded-full border-2 border-white/20 border-t-white" />
        <div className="space-y-1">
          <p className="text-sm font-medium text-white">{t("web.player.watch.preparing")}</p>
          <p className="text-xs text-white/55">{t("web.player.watch.preparingDetail")}</p>
        </div>
      </div>
    </div>
  );
}

/**
 * The server answers the same 404 for a missing title and one the profile may
 * not see, so the copy says neither, as the item page does.
 */
function playbackUnavailableMessage(t: Translate, error: Error): string {
  if (isNotFoundProblem(error)) {
    return t("web.player.watch.titleUnavailable");
  }
  return error.message || t("web.player.watch.itemNotFound");
}

function PlaybackUnavailableScreen({ error, onBack }: { error: Error; onBack: () => void }) {
  const t = useT();
  return (
    <div className="bg-background fixed inset-0 z-50 flex items-center justify-center px-6">
      <div className="surface-panel-subtle flex max-w-md flex-col items-center gap-4 rounded-[1.8rem] px-8 py-8 text-center">
        <div className="space-y-2">
          <p className="text-base font-semibold text-white">
            {t("web.player.watch.playbackUnavailable")}
          </p>
          <div className="text-sm text-white/60">{playbackUnavailableMessage(t, error)}</div>
        </div>
        <button
          onClick={onBack}
          type="button"
          className="rounded-[0.95rem] bg-white/10 px-4 py-2 text-sm font-medium text-white transition-colors hover:bg-white/20"
        >
          {t("player.goBack")}
        </button>
      </div>
    </div>
  );
}

export function WatchPlaybackProvider({ children }: { children: ReactNode }) {
  const navigate = useViewTransitionNavigate();
  const [state, dispatch] = useReducer(watchPlaybackReducer, undefined, createEmptyPlaybackState);
  const [snapshotStore] = useState(createWatchPlaybackSnapshotStore);
  const stateRef = useRef(state);
  const suppressNextPictureInPictureExitRef = useRef<string | null>(null);
  const { profile } = useCurrentProfile();
  const profileId = profile?.id ?? null;
  const playbackProfileRef = useRef<string | null>(null);

  useEffect(() => {
    stateRef.current = state;
  }, [state]);

  // Playback belongs to the profile that started it. When the household
  // switches profiles the player must not keep serving the old profile's
  // media: tear it down. PlaybackConfigProvider keeps the teardown's last
  // report and stop on the old profile.
  useEffect(() => {
    if (!state.request) {
      playbackProfileRef.current = null;
      return;
    }
    if (playbackProfileRef.current === null) {
      playbackProfileRef.current = profileId;
      return;
    }
    if (playbackProfileRef.current !== profileId) {
      playbackProfileRef.current = null;
      if (typeof document !== "undefined" && document.pictureInPictureElement) {
        document.exitPictureInPicture().catch(() => {});
      }
      dispatch({ type: "STOP_PLAYBACK" });
    }
  }, [profileId, state.request]);

  const syncRouteRequest = useCallback((request: WatchRouteRequest) => {
    // A post-roll start adopts its request before the route syncs, so the
    // automatic marker is consumed whether or not the request is new.
    const automatic = consumeAutomaticStart(request.contentId);
    if (!automatic && stateRef.current.request?.requestKey !== request.requestKey) {
      resetStillWatchingStreak();
    }
    dispatch({ type: "SYNC_ROUTE_REQUEST", request });
  }, []);

  const handleRouteExit = useCallback((requestKey: string) => {
    dispatch({ type: "ROUTE_LEFT", requestKey });
  }, []);

  const minimizePlayback = useCallback(() => {
    const requestKey = stateRef.current.request?.requestKey;
    if (!requestKey) {
      return;
    }

    dispatch({ type: "MINIMIZE_PLAYBACK", requestKey });
  }, []);

  const startPlayback = useCallback(
    (input: WatchPlaybackStartInput | WatchRouteRequest, trigger: PlaybackStartTrigger) => {
      const request = normalizeWatchPlaybackRequest(input);
      if (trigger === "viewer") resetStillWatchingStreak();
      else expectAutomaticStart(request.contentId);
      // Press-play-to-first-frame starts here, before any navigation or
      // Picture-in-Picture exit the viewer also waits for. The route rebuilds
      // the same request key, so the player's session can claim the mark.
      // Nobody pressed Play for an automatic start, so it leaves no mark and
      // its first_frame goes out without a duration.
      if (trigger === "viewer") markPlaybackIntent(request.requestKey);
      const current = stateRef.current;
      const currentRequestKey = current.request?.requestKey ?? null;
      const hasActivePictureInPicture =
        current.pictureInPictureActive &&
        typeof document !== "undefined" &&
        !!document.pictureInPictureElement;

      const continueStartPlayback = (forceForeground = false) => {
        if (
          !forceForeground &&
          current.request &&
          current.mode !== "foreground" &&
          current.mode !== "post-roll"
        ) {
          dispatch({
            type: "START_PLAYBACK",
            request,
            mode: "background-bar",
          });
          // No route follows a background start, so nothing else would use
          // up its automatic marker, and a later pick of this title from a
          // link would keep the count.
          consumeAutomaticStart(request.contentId);
          return;
        }

        // Eagerly kick off WatchPage chunk loading and dispatch foreground
        // playback state before routing so watch-detail and playback start do
        // not wait for WatchRoute's lazy mount and passive effect cycle. A
        // start for the request already loaded (a title in picture-in-picture
        // brought back with the same parameters) is left to the route sync,
        // which keeps its transport; a fresh state would drop it.
        void importWatchPage();
        if (current.mode === "post-roll" || currentRequestKey !== request.requestKey) {
          dispatch({
            type: "START_PLAYBACK",
            request,
            mode: "foreground",
          });
        }

        navigate(buildWatchHref(request), {
          state: buildWatchLocationState(request),
          viewTransition: false,
        });
      };

      if (hasActivePictureInPicture) {
        if (current.mode !== "foreground" && currentRequestKey) {
          suppressNextPictureInPictureExitRef.current = currentRequestKey;
        }

        document
          .exitPictureInPicture()
          .catch(() => {
            if (
              current.mode !== "foreground" &&
              suppressNextPictureInPictureExitRef.current === currentRequestKey
            ) {
              suppressNextPictureInPictureExitRef.current = null;
            }
          })
          .finally(() => {
            window.setTimeout(() => {
              if (
                current.mode !== "foreground" &&
                suppressNextPictureInPictureExitRef.current === currentRequestKey
              ) {
                suppressNextPictureInPictureExitRef.current = null;
              }
              continueStartPlayback(true);
            }, 0);
          });
        return;
      }

      continueStartPlayback();
    },
    [navigate],
  );

  const stopPlayback = useCallback(() => {
    suppressNextPictureInPictureExitRef.current = null;
    if (typeof document !== "undefined" && document.pictureInPictureElement) {
      document.exitPictureInPicture().catch(() => {});
    }
    dispatch({ type: "STOP_PLAYBACK" });
  }, []);

  const exitPlayback = useCallback((_options?: { destinationHref?: string }) => {
    suppressNextPictureInPictureExitRef.current = null;
    if (typeof document !== "undefined" && document.pictureInPictureElement) {
      document.exitPictureInPicture().catch(() => {});
    }
    dispatch({ type: "EXIT_PLAYBACK" });
  }, []);

  const enterPostRoll = useCallback((requestKey: string) => {
    dispatch({ type: "ENTER_POSTROLL", requestKey });
  }, []);

  const returnToWatch = useCallback(() => {
    const current = stateRef.current;
    const request = current.request;
    if (!request) return;

    if (
      current.pictureInPictureActive &&
      typeof document !== "undefined" &&
      document.pictureInPictureElement
    ) {
      dispatch({ type: "REQUEST_RETURN_TO_WATCH", requestKey: request.requestKey });
      document.exitPictureInPicture().catch(() => {});
      return;
    }

    navigate(buildWatchHref(request), {
      replace: true,
      state: buildWatchLocationState(request),
    });
  }, [navigate]);

  const setPictureInPictureActive = useCallback(
    (requestKey: string, change: PlayerPictureInPictureChange) => {
      if (change.active) {
        dispatch({ type: "ENTER_PIP", requestKey });
        return;
      }

      const suppressed = suppressNextPictureInPictureExitRef.current === requestKey;
      if (suppressed) {
        suppressNextPictureInPictureExitRef.current = null;
      }

      dispatch({
        type: "LEAVE_PIP",
        requestKey,
        playbackContinues: change.playbackContinues,
        suppressed,
      });
    },
    [],
  );

  const clearPendingReturnNavigation = useCallback((requestKey: string) => {
    dispatch({ type: "CLEAR_PENDING_RETURN_NAVIGATION", requestKey });
  }, []);

  // A layout effect, so the store knows a new request before the passive
  // effects of the commit that starts it. The host can mount an already loaded
  // title's player in that commit, and the player reports from its first effect.
  useLayoutEffect(() => {
    snapshotStore.setRequest(state.request);
  }, [snapshotStore, state.request]);

  // Time updates go to the snapshot store, not the reducer, so they leave the
  // controller value (and every component that reads it) untouched.
  const updatePlaybackSnapshot = useCallback(
    (requestKey: string, snapshot: WatchPlaybackSnapshot) => {
      snapshotStore.report(requestKey, snapshot);
    },
    [snapshotStore],
  );

  const setTransportControls = useCallback(
    (requestKey: string, controls: WatchPlaybackTransportControls | null) => {
      dispatch({ type: "SET_TRANSPORT", requestKey, transport: controls });
    },
    [],
  );

  const location = useLocation();
  // Resolve the profile's current room once for all catalog menus.
  const live = useLiveRoomPresence(
    !state.request?.roomId && !location.pathname.startsWith("/rooms"),
  );
  const guard = usePartyPlaybackGuard({ startPlayback, syncRouteRequest });
  const value = useMemo<WatchPlaybackControllerValue>(
    () => ({
      state,
      hasDetachedPlayback:
        !!state.request && state.mode !== "foreground" && state.mode !== "post-roll",
      isBackgroundBarVisible:
        !!state.request && state.mode !== "foreground" && state.mode !== "post-roll",
      startPlayback: guard.startPlayback,
      minimizePlayback,
      exitPlayback,
      stopPlayback,
      enterPostRoll,
      returnToWatch,
      syncRouteRequest: guard.syncRouteRequest,
      handleRouteExit,
      setPictureInPictureActive,
      clearPendingReturnNavigation,
      updatePlaybackSnapshot,
      setTransportControls,
    }),
    [
      state,
      guard.startPlayback,
      minimizePlayback,
      exitPlayback,
      stopPlayback,
      enterPostRoll,
      returnToWatch,
      guard.syncRouteRequest,
      handleRouteExit,
      setPictureInPictureActive,
      clearPendingReturnNavigation,
      updatePlaybackSnapshot,
      setTransportControls,
    ],
  );

  return (
    <WatchPlaybackSnapshotStoreContext.Provider value={snapshotStore}>
      <WatchPlaybackControllerContext.Provider value={value}>
        <LiveRoomContext.Provider value={live}>{children}</LiveRoomContext.Provider>
        {guard.dialog}
      </WatchPlaybackControllerContext.Provider>
    </WatchPlaybackSnapshotStoreContext.Provider>
  );
}

export function WatchPlaybackHost() {
  return (
    <PlaybackFullscreenRoot>
      <WatchPlaybackHostContent />
    </PlaybackFullscreenRoot>
  );
}

function WatchPlaybackHostContent() {
  // The host is mounted on every screen, the login screen included; its
  // settings reads wait for a session instead of answering 401.
  const { user } = useAuth();
  const signedIn = user !== null;
  const seekPreferences = useSeekPreferences("video", { enabled: signedIn });
  const controller = useContext(WatchPlaybackControllerContext);
  if (!controller) {
    throw new Error("Watch playback host is unavailable outside WatchPlaybackProvider");
  }

  const {
    state,
    clearPendingReturnNavigation,
    exitPlayback,
    minimizePlayback,
    setPictureInPictureActive,
    stopPlayback,
    updatePlaybackSnapshot,
    setTransportControls,
  } = controller;
  const queryClient = useQueryClient();
  const location = useLocation();
  const navigate = useViewTransitionNavigate();
  const { profile: currentProfile } = useCurrentProfile();
  const playbackProfileId = currentProfile?.id ?? null;
  const networkTier = usePlaybackNetworkTier();
  const canEditMarkers = canEditMarkersForUser(user, currentProfile);
  const settingsCapabilities = useSettingsCapabilities({ enabled: signedIn });
  // Three answers, not two: the connected server defines the enum, it provably
  // does not, or nobody knows yet. settingsCapabilitiesSupportKey collapses the
  // last two into false, so whether any answer has arrived separates them. A
  // failed background refetch keeps the last good answer as `data` under an
  // error status; that answer still counts, or the settings read below would
  // drop every revision-gated key mid-session.
  const capabilitiesKnown = settingsCapabilities.data !== undefined;
  const supportsIntroSkipMode =
    capabilitiesKnown &&
    settingsCapabilitiesSupportKey(
      settingsCapabilities.data,
      SETTING_KEYS.PLAYBACK_INTRO_SKIP_MODE,
    );
  // A server below revision 20 rejects the whole batch for a key it does not
  // define, so the cellular pair is read only where the server has it.
  const supportsCellularQuality =
    capabilitiesKnown &&
    settingsCapabilitiesSupportKey(
      settingsCapabilities.data,
      SETTING_KEYS.PLAYBACK_CELLULAR_PREFERRED_QUALITY,
    );
  // The two marker-provenance keys arrived together, so one gate covers both.
  // They are read only where the server defines them: an older server rejects
  // the whole batch for a key it does not know, which would take the skip-mode
  // read down with it.
  const supportsMarkerProvenance =
    capabilitiesKnown &&
    settingsCapabilitiesSupportKey(
      settingsCapabilities.data,
      SETTING_KEYS.PLAYBACK_SHOW_MARKER_CONFIDENCE,
    );
  // Whether Next Up can be turned off: a server below revision 33 does not
  // define the key and rejects the whole batch for it.
  const supportsNextUpEnabled =
    capabilitiesKnown &&
    settingsCapabilitiesSupportKey(
      settingsCapabilities.data,
      SETTING_KEYS.PLAYBACK_NEXT_UP_ENABLED,
    );
  // Resolved through the contract, so a device override winning over the
  // profile's own choice is the manifest's resolution order rather than a
  // precedence rule spelled out here.
  //
  // All three skip preferences are read, not just intros. The manifest declares
  // every one of them at profile_device, but only the intro override was ever
  // consulted, so a recap or preview override an admin (or the user) set on a
  // device silently did nothing. One batched read costs no more than the single
  // key did and makes all three behave as the contract says they do.
  const supportsBufferingQualityMode =
    capabilitiesKnown &&
    settingsCapabilitiesSupportKey(
      settingsCapabilities.data,
      SETTING_KEYS.PLAYBACK_BUFFERING_QUALITY_MODE,
    );
  const playbackSettings = useEffectiveSettings({
    keys: [
      ...(supportsBufferingQualityMode ? [SETTING_KEYS.PLAYBACK_BUFFERING_QUALITY_MODE] : []),
      supportsIntroSkipMode
        ? SETTING_KEYS.PLAYBACK_INTRO_SKIP_MODE
        : SETTING_KEYS.PLAYBACK_AUTO_SKIP_INTRO,
      SETTING_KEYS.PLAYBACK_AUTO_SKIP_RECAP,
      // How long before the end of the file Next Up opens, and whether it
      // opens at all.
      SETTING_KEYS.PLAYBACK_NEXT_UP_PROMPT_SECONDS,
      ...(supportsNextUpEnabled ? [SETTING_KEYS.PLAYBACK_NEXT_UP_ENABLED] : []),
      // The resolution cap, which the quality picker writes canonically and
      // no longer mirrors into the profile column playback used to read.
      SETTING_KEYS.PLAYBACK_PREFERRED_QUALITY,
      // The bandwidth cap that pairs with it; the player keeps its startup
      // tier under this so the setting does what its label says.
      SETTING_KEYS.PLAYBACK_MAX_BITRATE_KBPS,
      // The pair that replaces those two on a metered link, as in the apps.
      ...(supportsCellularQuality
        ? [
            SETTING_KEYS.PLAYBACK_CELLULAR_PREFERRED_QUALITY,
            SETTING_KEYS.PLAYBACK_CELLULAR_MAX_BITRATE_KBPS,
          ]
        : []),
      // Whether the skip prompt says where the marker came from, and how much
      // the source trusted it.
      ...(supportsMarkerProvenance
        ? [SETTING_KEYS.PLAYBACK_SHOW_MARKER_CONFIDENCE, SETTING_KEYS.PLAYBACK_SHOW_MARKER_SOURCE]
        : []),
    ],
    enabled: signedIn,
  });
  const effectivePlaybackSettings = playbackSettings.data;
  const loadedBufferingMode = supportsBufferingQualityMode
    ? (effectivePlaybackSettings?.[SETTING_KEYS.PLAYBACK_BUFFERING_QUALITY_MODE]?.value as
        | BufferingMode
        | undefined)
    : undefined;
  useEffect(() => {
    if (loadedBufferingMode) rememberBufferingMode(playbackProfileId, loadedBufferingMode);
  }, [loadedBufferingMode, playbackProfileId]);
  const request = state.request;
  const isForegroundMode = request != null && state.mode === "foreground";
  const {
    data: item,
    error,
    isFetching: isFetchingItem,
  } = useWatchDetail(request?.contentId, request?.fileId, request?.libraryId);
  const [renderedSession, setRenderedSession] = useState<{
    request: WatchRouteRequest;
    item: WatchDetail;
  } | null>(null);

  useEffect(() => {
    if (!request) {
      setRenderedSession(null);
      return;
    }

    if (item && item.content_id === request.contentId) {
      setRenderedSession({ request, item });
    }
  }, [item, request]);

  const hasResolvedItemForRequest = !!request && !!item && item.content_id === request.contentId;
  const allowProvisionalForRequest =
    !!request && !hasResolvedItemForRequest && (isForegroundMode || renderedSession === null);
  const cachedItemDetail = allowProvisionalForRequest
    ? queryClient.getQueryData<ItemDetail>(
        catalogKeys.itemDetail(request.contentId, request.libraryId),
      )
    : undefined;
  const provisionalWatchDetail = allowProvisionalForRequest
    ? buildProvisionalWatchDetail(request, cachedItemDetail)
    : null;
  const isProvisionalItem = allowProvisionalForRequest && provisionalWatchDetail != null;
  const activeRequest =
    hasResolvedItemForRequest || isForegroundMode || isProvisionalItem
      ? request
      : (renderedSession?.request ?? null);
  const activeItem =
    hasResolvedItemForRequest || isForegroundMode || isProvisionalItem
      ? hasResolvedItemForRequest
        ? item
        : (provisionalWatchDetail?.detail ?? null)
      : (renderedSession?.item ?? null);
  const isForeground = activeRequest != null && state.mode === "foreground";
  const requestKey = activeRequest?.requestKey ?? null;

  // Leaving the player marks these surfaces stale at once (below), but the
  // stop is still in flight then. Read them again once it lands.
  const handleSessionStopped = useCallback(
    () => void refreshPlaybackSurfaceQueries(queryClient),
    [queryClient],
  );

  useEffect(() => {
    if (!requestKey) return;

    return () => {
      void invalidatePlaybackSurfaceQueries(queryClient);
    };
  }, [queryClient, requestKey]);

  useEffect(() => {
    if (!request || state.pendingReturnNavigation !== request.requestKey) {
      return;
    }

    const fallbackItemHref = buildWatchItemHref(request);
    const returnHref = request.returnHref ?? fallbackItemHref;
    const currentHref = `${location.pathname}${location.search}`;
    if (currentHref === returnHref) {
      clearPendingReturnNavigation(request.requestKey);
      return;
    }

    let cancelled = false;

    const prefetchAndNavigate = async () => {
      if (request.returnHref) {
        clearPendingReturnNavigation(request.requestKey);
        navigate(returnHref, { up: true, replace: true });
        return;
      }

      try {
        await queryClient.fetchQuery({
          queryKey: catalogKeys.itemDetail(request.contentId, request.libraryId),
          queryFn: ({ signal }) =>
            fetchCatalogItemDetail(request.contentId, request.libraryId, { signal }),
        });
      } catch {
        // Best effort; still navigate so PiP flow is not blocked by a failed prefetch.
      }

      if (!cancelled) {
        clearPendingReturnNavigation(request.requestKey);
        navigate(fallbackItemHref, { up: true, replace: true });
      }
    };

    void prefetchAndNavigate();

    return () => {
      cancelled = true;
    };
  }, [
    clearPendingReturnNavigation,
    location.pathname,
    location.search,
    navigate,
    queryClient,
    request,
    state.pendingReturnNavigation,
  ]);

  useEffect(() => {
    if (!request || state.mode === "foreground" || !state.shouldReturnToWatchPage) {
      return;
    }

    navigate(buildWatchHref(request), {
      replace: true,
      state: buildWatchLocationState(request),
    });
  }, [navigate, request, state.mode, state.shouldReturnToWatchPage]);

  const applyExitStateToCache = useCallback(
    (exitState?: PlaybackExitState) => {
      const contentId = activeItem?.content_id ?? activeRequest?.contentId;
      if (!contentId || !exitState || exitState.positionSeconds <= 0) {
        return;
      }

      // The item keeps one position for all of its parts.
      const variants = activeItem?.playback_variants;
      const isPart = mayPlayAPart(variants, exitState.lastFileId);
      const itemPosition = isPart
        ? multipartItemPosition(variants, exitState.lastFileId, exitState.positionSeconds)
        : { position: exitState.positionSeconds, duration: exitState.durationSeconds };
      if (!itemPosition) return;
      applyPlaybackProgressToCache(queryClient, {
        contentId,
        positionSeconds: itemPosition.position,
        durationSeconds: itemPosition.duration,
        lastFileId: exitState.lastFileId,
        lastResolution: exitState.lastResolution,
        lastHDR: exitState.lastHDR,
        lastCodecVideo: exitState.lastCodecVideo,
        lastEditionKey: exitState.lastEditionKey,
      });
    },
    [activeItem, activeRequest, queryClient],
  );

  const handleExit = useCallback(
    async (exitState?: PlaybackExitState, roomAction?: "changeTitle") => {
      applyExitStateToCache(exitState);

      if (state.mode !== "foreground" && state.mode !== "post-roll") {
        exitPlayback(
          exitState?.destinationHref ? { destinationHref: exitState.destinationHref } : undefined,
        );
        return;
      }

      if (activeRequest) {
        if (exitState?.destinationHref) {
          exitPlayback({ destinationHref: exitState.destinationHref });
          // Leaving playback is backward motion, but `replace` still stands:
          // the watch entry must not survive for Forward to walk back into.
          navigate(exitState.destinationHref, {
            up: true,
            replace: true,
          });
          return;
        }

        if (activeRequest.roomId && activeRequest.roomToken) {
          exitPlayback();
          const roomReturn = buildRoomReturnNavigation(activeRequest);
          navigate(roomReturn.href, {
            up: true,
            replace: true,
            state: { ...roomReturn.state, openPartyPicker: roomAction === "changeTitle" },
          });
          return;
        }

        exitPlayback();
        navigate(buildPlaybackReturnHref(activeRequest), {
          up: true,
          replace: true,
        });
        return;
      }

      exitPlayback();
      navigate(-1);
    },
    [activeRequest, applyExitStateToCache, exitPlayback, navigate, state.mode],
  );

  const handleMinimize = useCallback(
    async (exitState?: PlaybackExitState) => {
      applyExitStateToCache(exitState);

      if (state.mode !== "foreground") {
        return;
      }

      const returnHref = activeRequest ? buildPlaybackReturnHref(activeRequest) : "/";
      flushSync(() => {
        minimizePlayback();
      });
      navigate(returnHref, {
        up: true,
        replace: true,
      });
    },
    [activeRequest, applyExitStateToCache, minimizePlayback, navigate, state.mode],
  );

  const handleNavigateEpisode = useCallback(
    (nextContentId: string, trigger: PlaybackStartTrigger) => {
      if (!activeRequest) return;
      if (activeRequest.roomId && activeRequest.roomToken) {
        const roomReturn = buildRoomReturnNavigation(activeRequest);
        navigate(roomReturn.href, { replace: true, state: roomReturn.state });
        return;
      }

      if (trigger === "automatic") recordAutoAdvance();
      controller.startPlayback(
        {
          contentId: nextContentId,
          libraryId: activeRequest.libraryId,
        },
        trigger,
      );
    },
    [activeRequest, controller, navigate],
  );

  // A start the player asks for: the file of a cited line, or the way back from one. It stays in
  // the library and leaves to the same page as the title it starts from.
  const handleStartFromPlayer = useCallback(
    (start: WatchPlaybackStartInput) => {
      if (!activeRequest) return;
      controller.startPlayback(
        { libraryId: activeRequest.libraryId, returnHref: activeRequest.returnHref, ...start },
        "viewer",
      );
    },
    [activeRequest, controller],
  );
  // The return target the viewer dismissed. Every start carries its own, so only this one stays
  // gone, through a player that mounts again.
  const [droppedReturn, setDroppedReturn] = useState<WatchRouteRequest["returnTarget"]>();

  // -- Shuffle: the server picks what plays next --
  const shuffleId = activeRequest?.shuffleId;

  // A series-owned extra (trailer, featurette, ...) carries the series' id,
  // but it has no place in the episode order: it plays to its end and goes
  // back to where it was started, like a movie.
  const isExtra = activeItem?.type === "extra";
  const episodeSeriesId = isExtra ? undefined : activeItem?.series_id;

  // -- Series episodes for next-episode navigation --
  // A shuffle replaces the series order, so it loads none and the player
  // offers no sequential next or previous episode.
  const seriesId = shuffleId ? undefined : episodeSeriesId;
  const currentSeason = activeItem?.season_number ?? 0;
  const { episodes: seriesEpisodes } = useSeriesEpisodes(
    seriesId,
    currentSeason,
    activeRequest?.libraryId,
  );

  // Find the next episode from the populated list.
  const nextEpisodeRef = useMemo<EpisodeRef | null>(() => {
    if (!activeItem || !episodeSeriesId || !seriesEpisodes.length) return null;
    const idx = indexOfEpisodeRow(
      seriesEpisodes,
      activeItem.season_number ?? 0,
      activeItem.episode_number ?? 0,
    );
    if (idx < 0 || idx >= seriesEpisodes.length - 1) return null;
    return seriesEpisodes[idx + 1] ?? null;
  }, [activeItem, episodeSeriesId, seriesEpisodes]);

  // -- Continue watching for On Deck carousel --
  const isPostRoll = state.mode === "post-roll";
  const { items: continueWatchingItems } = useContinueWatching(undefined, {
    enabled: isPostRoll,
  });

  const requestKeyValue = activeRequest?.requestKey ?? "";

  // -- Next Up: the early post-roll trigger and what the end of the file does --
  // A promptSeconds of 0 never opens post-roll early: "At end" leaves it to
  // the `ended` handler below, and Off closes the player there instead. Wait
  // for capabilities because the first read can omit next_up_enabled.
  // A paused or disabled query may never settle. Only wait while a read
  // is running. A known older server can safely omit the enabled key.
  const choiceKnown =
    capabilitiesKnown &&
    (!supportsNextUpEnabled ||
      effectivePlaybackSettings?.[SETTING_KEYS.PLAYBACK_NEXT_UP_ENABLED] !== undefined);
  const nextUp = resolveNextUp({
    settings: choiceKnown ? effectivePlaybackSettings : undefined,
    readFailed:
      playbackSettings.isError ||
      playbackSettings.isPaused ||
      settingsCapabilities.isError ||
      settingsCapabilities.isPaused,
    readPending:
      (capabilitiesKnown ? playbackSettings : settingsCapabilities).fetchStatus === "fetching",
    shuffled: Boolean(shuffleId),
  });
  const nextUpPromptSecondsRef = useRef(nextUp.promptSeconds);
  const nextUpAtEndRef = useRef(nextUp.atEnd);
  const pendingEndRef = useRef<{ exitState?: PlaybackExitState } | null>(null);
  useEffect(() => {
    nextUpPromptSecondsRef.current = nextUp.promptSeconds;
    nextUpAtEndRef.current = nextUp.atEnd;
  }, [nextUp.promptSeconds, nextUp.atEnd]);
  const postRollEnteredRef = useRef(false);
  const [postRollVideoEnded, setPostRollVideoEnded] = useState(false);

  // Refs to avoid stale closures in time-based callbacks.
  const modeRef = useRef(state.mode);
  useEffect(() => {
    modeRef.current = state.mode;
  }, [state.mode]);
  // Series episodes and shuffled items reach post-roll; other playback ends
  // on the detail page.
  const hasPostRollRef = useRef(false);
  const shuffledRef = useRef(false);
  // An item with a later part plays that part when this one ends, so its
  // post-roll waits for the last part rather than offering to skip the rest.
  const activeItemRef = useRef(activeItem);
  const requestFileIdRef = useRef(activeRequest?.fileId);
  useEffect(() => {
    hasPostRollRef.current = Boolean(episodeSeriesId || shuffleId);
    shuffledRef.current = Boolean(shuffleId);
    activeItemRef.current = activeItem;
    requestFileIdRef.current = activeRequest?.fileId;
  }, [activeItem, activeRequest?.fileId, episodeSeriesId, shuffleId]);

  // Reset post-roll tracking when the playback session changes.
  useEffect(() => {
    pendingEndRef.current = null;
    postRollEnteredRef.current = false;
    setPostRollVideoEnded(false);
  }, [requestKeyValue]);

  const handlePostRollClose = useCallback(() => {
    if (activeRequest) {
      stopPlayback();
      // A shuffle returns to the library, series, or collection it started
      // from rather than to whichever item happened to play last.
      navigate(
        activeRequest.shuffleId
          ? buildPlaybackReturnHref(activeRequest)
          : buildWatchItemHref(activeRequest),
        { up: true },
      );
    }
  }, [activeRequest, stopPlayback, navigate]);

  // -- Handle video ended → enter post-roll or exit --
  const handleEnded = useCallback(
    (exitState?: PlaybackExitState) => {
      if (!requestKeyValue) return;
      if (activeRequest?.roomId && activeRequest.roomToken) {
        stopPlayback();
        const roomReturn = buildRoomReturnNavigation(activeRequest);
        navigate(roomReturn.href, { up: true, replace: true, state: roomReturn.state });
        return;
      }

      const nextPartFileId = findNextPlaybackPartFileId(
        activeItem ?? undefined,
        exitState?.lastFileId,
      );
      if (nextPartFileId && activeRequest) {
        applyExitStateToCache(exitState);
        // The next part follows the end of this one; nobody pressed Play.
        controller.startPlayback(
          {
            contentId: activeRequest.contentId,
            fileId: nextPartFileId,
            // Force zero for this handoff without making reload restart the part.
            startNextPart: true,
            // The next part of a version the viewer picked, before Play or
            // in the player, is still the viewer's pick.
            versionPicked: activeRequest.versionPicked || exitState?.versionPinned,
            libraryId: activeRequest.libraryId,
            roomId: activeRequest.roomId,
            roomToken: activeRequest.roomToken,
            shuffleId: activeRequest.shuffleId,
            returnHref: activeRequest.returnHref,
          },
          "automatic",
        );
        return;
      }

      // The card starts its own countdown. Wait for the viewer's choice
      // before mounting it, even on a resume right at the end of the file.
      if (episodeSeriesId && nextUpAtEndRef.current === "pending") {
        if (modeRef.current === "foreground" || modeRef.current === "post-roll") {
          pendingEndRef.current = { exitState };
        }
        return;
      }

      // With Next Up off a series episode ends as the player's Close does:
      // no card, countdown or automatic next episode. Detached players
      // stay open, leaving the page the viewer is browsing alone.
      if (episodeSeriesId && nextUpAtEndRef.current === "close") {
        if (modeRef.current === "foreground" || modeRef.current === "post-roll") {
          void handleExit(exitState);
        }
        return;
      }

      // If post-roll was shown before the video ended, wait for the real
      // `ended` event before starting the autoplay countdown.
      if (modeRef.current === "post-roll") {
        setPostRollVideoEnded(true);
        return;
      }

      // Movies (no series_id) exit straight to the detail page — there's no
      // post-roll experience to fall through into — unless a shuffle picks
      // what plays next. An extra has no detail page of its own, so it goes
      // back to the page it was started from, or to its series when opened
      // from a direct link.
      if (!episodeSeriesId && !activeRequest?.shuffleId) {
        if (activeRequest) {
          stopPlayback();
          const ownerId = isExtra ? activeItem?.series_id : undefined;
          navigate(
            isExtra
              ? (activeRequest.returnHref ??
                  buildWatchItemHref(
                    ownerId ? { ...activeRequest, contentId: ownerId } : activeRequest,
                  ))
              : buildWatchItemHref(activeRequest),
            { up: true },
          );
        }
        return;
      }
      // Enter post-roll on ended: with Show Next Up set to "At end", or when
      // the early window was missed (a seek past it, a short file).
      // Applies whether or not a next episode exists; the screen renders an
      // end-of-series state when nextEpisodeRef is null.
      postRollEnteredRef.current = true;
      setPostRollVideoEnded(true);
      controller.enterPostRoll(requestKeyValue);
    },
    [
      requestKeyValue,
      activeRequest,
      activeItem,
      episodeSeriesId,
      isExtra,
      applyExitStateToCache,
      stopPlayback,
      navigate,
      controller,
      handleExit,
    ],
  );

  useEffect(() => {
    const pending = pendingEndRef.current;
    if (!pending || nextUp.atEnd === "pending") return;
    pendingEndRef.current = null;
    if (state.mode === "foreground" || state.mode === "post-roll") handleEnded(pending.exitState);
  }, [handleEnded, nextUp.atEnd, state.mode]);

  const handlePictureInPictureChange = useCallback(
    (change: PlayerPictureInPictureChange) => {
      if (!requestKeyValue) return;
      setPictureInPictureActive(requestKeyValue, change);
    },
    [requestKeyValue, setPictureInPictureActive],
  );
  const inRoom = Boolean(activeRequest?.roomId && activeRequest.roomToken);
  const handlePlaybackStateChange = useCallback(
    (snapshot: PlayerPlaybackStateChange) => {
      if (!requestKeyValue) return;
      updatePlaybackSnapshot(requestKeyValue, snapshot);
      if (snapshot.ended === false) pendingEndRef.current = null;

      // Only series episodes and shuffles reach post-roll. Waiting until the
      // item plays keeps the screen's download out of the way of the first
      // frame.
      if (hasPostRollRef.current && snapshot.playing && nextUpAtEndRef.current === "post-roll") {
        prefetchPlayingNextScreen(shuffledRef.current);
      }

      // Enter post-roll early when the episode reaches the viewer's Show Next
      // Up window before the end of the file.
      // Fires regardless of whether a next episode exists so the end-of-
      // series case still gets a graceful overlay instead of an HLS tail loop.
      // A Watch Together room decides what follows for everyone: it returns to
      // its lobby when the item finishes. The player's room exit only goes
      // back to the room from the foreground, so post-roll would leave the
      // member on an empty player page.
      if (
        !postRollEnteredRef.current &&
        !inRoom &&
        hasPostRollRef.current &&
        modeRef.current === "foreground" &&
        isInNextUpPromptWindow(
          snapshot.currentTime,
          snapshot.duration,
          nextUpPromptSecondsRef.current,
        ) &&
        // The player's file decides, since without one on the request the
        // item may hold both single- and multi-part versions.
        !hasLaterPart(
          activeItemRef.current ?? undefined,
          snapshot.fileId ?? requestFileIdRef.current,
        )
      ) {
        postRollEnteredRef.current = true;
        setPostRollVideoEnded(false);
        controller.enterPostRoll(requestKeyValue);
      }
    },
    [requestKeyValue, updatePlaybackSnapshot, controller, inRoom],
  );
  const handlePlaybackTransportReady = useCallback(
    (controls: WatchPlaybackTransportControls | null) => {
      if (!requestKeyValue) return;
      setTransportControls(requestKeyValue, controls);
    },
    [requestKeyValue, setTransportControls],
  );

  const handleReturnFromPostRoll = useCallback(() => {
    if (!activeRequest) return;
    // Keep postRollEnteredRef true so the time-based trigger doesn't
    // immediately re-enter post-roll on the next timeupdate.
    setPostRollVideoEnded(false);
    controller.syncRouteRequest(activeRequest);
  }, [activeRequest, controller]);

  // A viewer can turn off Next Up on another device during the credits or
  // countdown. Restore the playing video, or take the ordinary exit.
  useEffect(() => {
    if (!isPostRoll || !episodeSeriesId || nextUp.atEnd !== "close") return;
    if (postRollVideoEnded) {
      void handleExit();
    } else if (activeRequest) {
      // Only a manual dismissal suppresses the card if Next Up is re-enabled.
      postRollEnteredRef.current = false;
      controller.syncRouteRequest(activeRequest);
    }
  }, [
    isPostRoll,
    episodeSeriesId,
    nextUp.atEnd,
    postRollVideoEnded,
    handleExit,
    activeRequest,
    controller,
  ]);

  // Without the post-roll screen, whose chunk failed to load, act as if the
  // viewer dismissed it: back to the full player while the episode still plays,
  // or on to the detail page once it has ended.
  const handlePostRollUnavailable = useCallback(() => {
    if (postRollVideoEnded) {
      handlePostRollClose();
    } else {
      handleReturnFromPostRoll();
    }
  }, [postRollVideoEnded, handlePostRollClose, handleReturnFromPostRoll]);

  if (!request) {
    return null;
  }

  if (!activeRequest || !activeItem) {
    if (!isForeground) {
      return null;
    }

    // The detail read failed for this request and is not being retried, so
    // waiting on it would hold the preparing screen forever. The query is
    // keyed by the title, file, and library, so an error from an earlier
    // title cannot land here; a refetch of the same title waits for its answer.
    if (error && !isFetchingItem) {
      return <PlaybackUnavailableScreen error={error} onBack={() => navigate(-1)} />;
    }

    return <PlaybackPreparingScreen sameCover={request.lineSeconds != null} />;
  }

  // The player has its title's detail from here on, and `error` may still be
  // set: a refetch of that detail failed (a catalog event landing in a server
  // restart, say), or, outside the foreground, a newer request's first read
  // did. Neither ends the title that plays; its stream carries its own
  // authorization.

  const { qualityPreference: canonicalQuality, maxBitrateKbps } = playbackQualitySettings(
    effectivePlaybackSettings,
    networkTier,
  );
  const baseWatchPageProps = buildWatchPageProps({
    request: activeRequest,
    item: activeItem,
    currentProfile,
    seriesEpisodes,
    // The session reads a legacy "original" as "auto". Undefined until the
    // read resolves, which leaves the profile-column fallback in place rather
    // than blocking playback on a settings fetch.
    qualityPreference: canonicalQuality,
  });
  // Before watch/{id} lands, omit any potentially stale cached resume position
  // so POST /api/v2/playback/start lets the server apply authoritative saved
  // progress. Without cached effective subtitle defaults, hold auto-selection
  // at "off" until watch/{id} hydrates so a profile default cannot trigger a
  // spurious burn-in replan before a series override arrives.
  const startAtZeroProvisional = activeRequest.restart || activeRequest.startNextPart === true;
  const watchPageProps = isProvisionalItem
    ? {
        ...baseWatchPageProps,
        initialPosition: activeRequest.startSeconds ?? 0,
        forceInitialPosition: startAtZeroProvisional || activeRequest.startSeconds != null,
        ...(!provisionalWatchDetail?.fromCachedDetail && activeRequest.prePlaySubtitleMode == null
          ? { subtitleMode: "off" as const }
          : {}),
      }
    : baseWatchPageProps;
  // The resolved answer already folds in the profile layer, so the props built
  // from the profile record are only the pre-resolution fallback.
  const resolvedBool = (key: SettingKey, fallback: boolean | undefined) =>
    (effectivePlaybackSettings?.[key]?.value as boolean | undefined) ?? fallback ?? false;

  // null means "the connected server's answer is not in yet", which the player
  // treats as "do not prompt and do not skip".
  //
  // Deferring is the deliberate choice over guessing. The profile DTO cannot
  // express `never`: the server mirrors it as auto_skip_intro=false, which
  // reads back as `ask`. Prompting on that guess can skip an intro the viewer
  // explicitly asked to keep, while a prompt that arrives a moment late — or
  // not at all — costs a manual seek. So the lossy fallback is used only where
  // it is the whole truth: against a server that provably has no enum to read.
  const introSkipMode: IntroSkipMode | null = (() => {
    if (supportsIntroSkipMode) {
      return (
        (effectivePlaybackSettings?.[SETTING_KEYS.PLAYBACK_INTRO_SKIP_MODE]?.value as
          | IntroSkipMode
          | undefined) ?? null
      );
    }
    if (!capabilitiesKnown) return null;
    // Legacy server. The resolved boolean is read rather than the profile
    // record so that a profile_device override — this browser told to skip
    // intros while the household profile is not — keeps working; the record
    // only carries the profile layer.
    const legacy = effectivePlaybackSettings?.[SETTING_KEYS.PLAYBACK_AUTO_SKIP_INTRO]?.value as
      | boolean
      | undefined;
    if (legacy === undefined) return watchPageProps.introSkipMode ?? null;
    return legacy ? "always" : "ask";
  })();
  // Until the profile's mode loads, or if the read fails, the mode this
  // browser saw last for the profile applies, and the default only when it
  // has seen none: the start does not wait, and a `never` profile keeps its
  // `ignore`. A server without the setting runs the default.
  const bufferingMode: BufferingMode =
    capabilitiesKnown && !supportsBufferingQualityMode
      ? "always"
      : (loadedBufferingMode ?? lastBufferingMode(playbackProfileId) ?? "always");
  const autoSkipRecap = resolvedBool(
    SETTING_KEYS.PLAYBACK_AUTO_SKIP_RECAP,
    watchPageProps.autoSkipRecap,
  );
  // Opt-in, and both default off: an untouched profile's prompt is unchanged.
  // A server that cannot answer either key leaves them false, which is the same
  // shape it would show if the viewer had turned them off.
  const showMarkerConfidence = resolvedBool(SETTING_KEYS.PLAYBACK_SHOW_MARKER_CONFIDENCE, false);
  const showMarkerSource = resolvedBool(SETTING_KEYS.PLAYBACK_SHOW_MARKER_SOURCE, false);

  const playerDisplayMode =
    state.mode === "foreground" ? "foreground" : isPostRoll ? "postroll" : "detached";

  return (
    <PlaybackConfigProvider onSessionStopped={handleSessionStopped}>
      {(isForeground || isPostRoll) && activeItem.title && <WatchPlaybackTitle item={activeItem} />}
      <Suspense
        fallback={
          isForeground || isPostRoll ? (
            <PlaybackPreparingScreen sameCover={request.lineSeconds != null} />
          ) : null
        }
      >
        <WatchIssueReport
          kind={watchPageProps.reportKind}
          contentId={watchPageProps.contentId}
          title={watchPageProps.title}
          seriesContext={watchPageProps.seriesContext}
        >
          <WatchPage
            {...watchPageProps}
            watchDetailPending={isProvisionalItem && isFetchingItem}
            maxBitrateKbps={maxBitrateKbps ?? null}
            networkTier={networkTier}
            introSkipMode={introSkipMode}
            showMarkerConfidence={showMarkerConfidence}
            showMarkerSource={showMarkerSource}
            bufferingMode={bufferingMode}
            autoSkipRecap={autoSkipRecap}
            canEditMarkers={canEditMarkers}
            playbackRequestKey={requestKeyValue}
            returnTarget={
              watchPageProps.returnTarget === droppedReturn
                ? undefined
                : watchPageProps.returnTarget
            }
            onDropReturnTarget={() => setDroppedReturn(activeRequest.returnTarget)}
            onStartPlayback={handleStartFromPlayer}
            onNavigateEpisode={handleNavigateEpisode}
            onEnded={handleEnded}
            onExit={handleExit}
            onMinimize={handleMinimize}
            displayMode={playerDisplayMode}
            autoEnterPictureInPicture={state.autoEnterPictureInPicture}
            onPictureInPictureChange={handlePictureInPictureChange}
            onPlaybackStateChange={handlePlaybackStateChange}
            onPlaybackTransportReady={handlePlaybackTransportReady}
            seekIntervals={{ back: seekPreferences.skipBack, forward: seekPreferences.skipForward }}
            onReturnFromPostRoll={isPostRoll ? handleReturnFromPostRoll : undefined}
          />
        </WatchIssueReport>
      </Suspense>
      {isPostRoll && nextUp.atEnd === "post-roll" && (
        <LocalErrorBoundary onError={handlePostRollUnavailable}>
          <Suspense fallback={null}>
            {activeRequest.shuffleId ? (
              <ShufflePlayingNext
                request={activeRequest}
                shuffleId={activeRequest.shuffleId}
                seriesId={activeItem.series_id}
                continueWatchingItems={continueWatchingItems}
                videoEnded={postRollVideoEnded}
                onPlayItem={(contentId: string) => handleNavigateEpisode(contentId, "viewer")}
                onClose={handlePostRollClose}
              />
            ) : (
              <PlayingNextScreen
                seriesId={activeItem.series_id}
                seriesTitle={activeItem.series_title}
                episodeLabels={activeItem.episode_labels}
                nextEpisode={nextEpisodeRef ?? undefined}
                continueWatchingItems={continueWatchingItems}
                videoEnded={postRollVideoEnded}
                onPlayNow={
                  nextEpisodeRef
                    ? (trigger) => handleNavigateEpisode(nextEpisodeRef.contentId, trigger)
                    : undefined
                }
                onPlayItem={(contentId: string) => handleNavigateEpisode(contentId, "viewer")}
                onClose={handlePostRollClose}
              />
            )}
          </Suspense>
        </LocalErrorBoundary>
      )}
    </PlaybackConfigProvider>
  );
}

export function WatchPlaybackBar() {
  const t = useT();
  const barRef = useRootHeightProperty("--watch-bar-height", { includeBottomInset: true });
  const controller = useContext(WatchPlaybackControllerContext);
  if (!controller) {
    throw new Error("Watch playback bar is unavailable outside WatchPlaybackProvider");
  }

  const { state, isBackgroundBarVisible, returnToWatch, stopPlayback } = controller;
  const request = state.request;
  const snapshot = useWatchPlaybackSnapshot(isBackgroundBarVisible ? request : null);
  const transport = state.transport;
  const { user } = useAuth();
  const seekPreferences = useSeekPreferences("video", { enabled: user !== null });
  const { data: item } = useWatchDetail(request?.contentId, request?.fileId, request?.libraryId);
  const [scrubValue, setScrubValue] = useState<number | null>(null);

  if (!isBackgroundBarVisible || !request) {
    return null;
  }

  const title = item?.series_title ?? item?.title ?? t("web.player.watch.preparing");
  const subtitle = buildPlaybackSubtitle(t, request, item);
  const displayedTime = scrubValue ?? snapshot?.currentTime ?? 0;

  // Starts where the shell's sidebar ends (`--app-sidebar-offset` is 0 where
  // none shows), so the bar centres on the content column, like the page's own
  // floating bars, instead of covering the foot of the sidebar. The offset
  // snaps when the sidebar collapses or expands; `follows-sidebar-collapse`
  // (app.css) moves the bar with the sidebar's animation instead. Its centre
  // moves half the sidebar's travel, hence the 98px.
  return (
    <div
      ref={barRef}
      className="follows-sidebar-collapse pointer-events-none fixed start-[calc(var(--app-sidebar-offset,0px)+0.75rem)] end-3 bottom-3 z-40 flex justify-center [--sidebar-follow-shift:98px]"
    >
      <div className="glass-dark border-border/70 pointer-events-auto w-full max-w-4xl rounded-2xl border px-4 py-3 shadow-[0_24px_80px_-32px_rgba(0,0,0,0.7)] backdrop-blur-xl">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center">
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-2">
              <div className="bg-primary/15 text-primary flex h-10 w-10 shrink-0 items-center justify-center rounded-xl">
                {/* eslint-disable-next-line silo/no-physical-direction -- centres the play triangle, which doesn't mirror */}
                <Play className="ml-0.5 h-4 w-4 fill-current" />
              </div>
              <div className="min-w-0">
                <div dir="auto" className="bidi-text truncate text-sm font-semibold text-white">
                  {title}
                </div>
                <div className="text-xs text-white/60">
                  {subtitle ??
                    (snapshot
                      ? t("web.player.bar.backgroundPlayback")
                      : t("web.player.watch.preparing"))}
                </div>
              </div>
              {state.pictureInPictureActive && (
                <div className="hidden shrink-0 items-center gap-1 rounded-full bg-white/8 px-2.5 py-1 text-[0.6875rem] font-medium text-white/75 sm:flex">
                  <PictureInPicture2 className="h-3.5 w-3.5" />
                  {t("web.player.bar.pip")}
                </div>
              )}
            </div>

            {/* The timeline reads left to right in every language, like the player's. */}
            <div dir="ltr" className="mt-3 space-y-1.5">
              <Slider
                dir="ltr"
                value={[displayedTime]}
                min={0}
                max={Math.max(snapshot?.duration ?? 0, 0)}
                step={1}
                thumbLabels={[t("web.player.bar.positionLabel")]}
                onKeyDownCapture={(event) => {
                  // Unmodified arrows skip by the profile's intervals; the
                  // slider keeps its own Shift+Arrow page step and modifier
                  // shortcuts.
                  if (!transport) return;
                  if (event.shiftKey || event.ctrlKey || event.altKey || event.metaKey) return;
                  if (event.key !== "ArrowLeft" && event.key !== "ArrowRight") return;
                  event.preventDefault();
                  event.stopPropagation();
                  if (event.key === "ArrowLeft") transport.skipBack();
                  else transport.skipForward();
                }}
                disabled={!transport || !snapshot || snapshot.duration <= 0}
                className="[&_[data-slot=slider-range]]:bg-primary -my-2 py-2 [&_[data-slot=slider-thumb]]:size-4 [&_[data-slot=slider-thumb]]:border-white/60 [&_[data-slot=slider-thumb]]:bg-white [&_[data-slot=slider-thumb]]:shadow-[0_2px_10px_rgba(0,0,0,0.35)] [&_[data-slot=slider-track]]:h-1.5 [&_[data-slot=slider-track]]:bg-white/10"
                onValueChange={([value]) => {
                  setScrubValue(value ?? 0);
                }}
                onValueCommit={([value]) => {
                  const nextValue = value ?? 0;
                  setScrubValue(null);
                  transport?.seekTo(nextValue);
                }}
              />
              <div className="flex items-center justify-between text-[0.6875rem] text-white/55 tabular-nums">
                <span>{formatTime(displayedTime)}</span>
                <span>{formatTime(snapshot ? snapshot.duration : 0)}</span>
              </div>
            </div>
          </div>

          <div dir="ltr" className="flex items-center gap-2">
            <Button
              variant="glass"
              size="icon"
              className="h-10 w-10 rounded-full"
              onClick={() => transport?.skipBack()}
              disabled={!transport}
              title={t("web.player.bar.skipBackTitle", { count: seekPreferences.skipBack })}
              aria-label={t("web.player.bar.skipBackTitle", { count: seekPreferences.skipBack })}
            >
              <SkipBack className="h-4 w-4" />
            </Button>
            <Button
              className="h-10 rounded-full px-4"
              onClick={() => transport?.playPause()}
              disabled={!transport}
            >
              {snapshot?.playing ? (
                <Pause className="me-2 h-4 w-4" />
              ) : (
                <Play className="me-2 h-4 w-4 fill-current" />
              )}
              {snapshot?.playing ? t("web.player.bar.pause") : t("web.player.bar.play")}
            </Button>
            <Button
              variant="glass"
              size="icon"
              className="h-10 w-10 rounded-full"
              onClick={() => transport?.skipForward()}
              disabled={!transport}
              title={t("web.player.bar.skipForwardTitle", { count: seekPreferences.skipForward })}
              aria-label={t("web.player.bar.skipForwardTitle", {
                count: seekPreferences.skipForward,
              })}
            >
              <SkipForward className="h-4 w-4" />
            </Button>
            <Button
              variant="glass"
              className="h-10 rounded-full px-4"
              onClick={returnToWatch}
              title={t("web.player.bar.returnTitle")}
            >
              <Tv className="me-2 h-4 w-4" />
              {t("web.player.bar.watch")}
            </Button>
            <Button
              variant="glass"
              size="icon"
              className="h-10 w-10 rounded-full"
              onClick={stopPlayback}
              title={t("web.player.bar.stopTitle")}
              aria-label={t("web.player.bar.stopTitle")}
            >
              <X className="h-4 w-4" />
            </Button>
          </div>
        </div>
      </div>
    </div>
  );
}

function WatchPlaybackTitle({ item }: { item: Pick<WatchDetail, "title" | "episode_number"> }) {
  const t = useT();
  useDocumentTitle(episodeName(t, item.episode_number, item.title));
  return null;
}
