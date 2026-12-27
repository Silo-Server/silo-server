import { useEffect, useRef, useState, useSyncExternalStore } from "react";
import { useQueryClient } from "@tanstack/react-query";

import { captureProfileRequestContext } from "@/api/client";
import {
  heartbeatTVLiveSession,
  readTVLiveSession,
  startTVLiveSession,
  stopTVLiveSession,
} from "@/api/v2/tvLive";
import { V2ProblemError } from "@/api/v2/request";
import type { TVCapabilities } from "@/api/v2/tv";
import { loadHls, playsParts } from "@/components/tv/liveHls";
import { fetchTVCapabilities, tvKeys, useTVProfileId } from "@/hooks/queries/tv";
import { afterRefusal, bitrateLimit, liveCapabilities, markHevcFailed } from "@/lib/tv/liveHevc";
import { onTVSessionEnded } from "@/lib/tv/sessionEnded";
import { LiveSessionController, type LiveState } from "@/lib/tv/liveSession";
import { withDeadline } from "@/lib/tv/liveSessionRules";
import { isServerNear } from "@/lib/tv/liveStart";
import { markUnplayable } from "@/lib/tv/unplayable";
import { playbackCapabilitiesV2 } from "@/player/start-v2";
import type { PlayerConfig } from "@/player/context/PlayerConfigContext";

/** How long a start waits to learn that the server begins on a fraction of a second. */
const QUICK_ANSWER_MS = 1_000;

/**
 * The server that has the channel's stream does not know of quick starts: in a cluster that
 * is being upgraded it can be older than the one that said there are any.
 */
const isQuickStartUnknown = (error: unknown) =>
  error instanceof V2ProblemError &&
  error.problem.errors?.some((e) => e.location === "body.client_capabilities.quick_start");

const newId = () =>
  globalThis.crypto?.randomUUID?.() ??
  `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}-${Math.random().toString(36).slice(2)}`;

/**
 * The live session of the watch page: one controller for as long as the page
 * is open, so going from one live channel to another is a switch the server
 * can serve from the same stream of a source.
 *
 * `liveChannelId` is the channel to play when the tuner says it is a live
 * channel; `null` when it says the channel is not one, which stops the
 * session; `undefined` while the tuner has not said (a tune in flight), which
 * leaves the session as it is.
 *
 * The session is stopped when the page goes away. Leaving for the profile
 * picker unmounts this page first, so the stop is sent as the profile that
 * started the session; a closing tab, and a page set aside for back and
 * forward, send it as a request the browser may finish after the page is gone.
 */
export function useLiveSession(
  liveChannelId: string | null | undefined,
  config: PlayerConfig,
  /** The channel the page is on, whatever is known of it. */
  pageChannelId?: string,
  /**
   * The most the viewer or the connection lets a stream take, as playback has
   * it: null for no limit, undefined while it isn't known.
   */
  maxBitrateKbps?: number | null,
) {
  const queryClient = useQueryClient();
  const profileId = useTVProfileId();
  const [limit] = useState(bitrateLimit);
  useEffect(() => limit.set(maxBitrateKbps), [limit, maxBitrateKbps]);
  const [controller] = useState(() => {
    // The session belongs to the profile that started it, so its requests
    // name that profile. The access token is read when a request is made: it
    // is renewed every few hours, and a stop sent from a closing page has no
    // chance to renew one that has run out.
    const started = captureProfileRequestContext();
    const call = () => {
      const now = captureProfileRequestContext();
      // After a sign-out, a sign-in as someone else, or a change of server,
      // the session is not this login's any more: the request goes out as it
      // was started, and the request layer refuses it as stale.
      if (
        !started ||
        !now ||
        now.authContextVersion !== started.authContextVersion ||
        now.serverOrigin !== started.serverOrigin
      )
        return { profileContext: started ?? undefined };
      return {
        profileContext: {
          ...now,
          profileId: started.profileId,
          profileToken: started.profileToken,
          profileTokenGeneration: started.profileTokenGeneration,
        },
      };
    };
    const cachedCapabilities = () =>
      queryClient.getQueryData<TVCapabilities>(tvKeys.capabilities(started?.profileId ?? null));
    // Known from the page before, nearly always. A start does not wait long for it.
    const quickStart = async () => {
      if (!playsParts() || !isServerNear()) return false;
      const known =
        cachedCapabilities() ??
        (await withDeadline(QUICK_ANSWER_MS, () =>
          fetchTVCapabilities(queryClient, profileId),
        ).catch(() => null));
      return known?.live_quick_start ?? false;
    };
    return new LiveSessionController({
      start: (channelId, body, signal) =>
        startTVLiveSession(channelId, body, { ...call(), signal }).catch((error: unknown) => {
          if (!isQuickStartUnknown(error)) throw error;
          const { quick_start: _, ...client_capabilities } = body.client_capabilities;
          const known = { ...body, client_capabilities };
          return startTVLiveSession(channelId, known, { ...call(), signal });
        }),
      read: (id, waitSeconds, signal) => readTVLiveSession(id, waitSeconds, { ...call(), signal }),
      holdsReads: () => cachedCapabilities()?.live_quick_start ?? false,
      heartbeat: (id, paused, stalls, signal) => {
        const takesStalls = cachedCapabilities()?.live_stall_reports;
        return heartbeatTVLiveSession(id, paused, takesStalls ? stalls : undefined, {
          ...call(),
          signal,
        });
      },
      stop: (id, options) => stopTVLiveSession(id, { ...call(), ...options }),
      installationId: async () => {
        const capabilities = await playbackCapabilitiesV2(config);
        return capabilities.installation_id ?? "";
      },
      newId,
      now: Date.now,
      hidden: () => document.visibilityState === "hidden",
      offline: () => navigator.onLine === false,
      capabilities: async (channelId) => {
        // The player's code comes while the channel does, not after it.
        void loadHls().catch(() => {});
        const [taken, quick] = await Promise.all([
          liveCapabilities(
            channelId,
            async () => (await fetchTVCapabilities(queryClient, profileId)).live_hevc,
            limit.get,
          ),
          quickStart(),
        ]);
        return quick ? { ...taken, quick_start: true } : taken;
      },
      onHevcFailed: markHevcFailed,
      afterRefusal,
      onUnsupported: markUnplayable,
      onLineupChanged: () =>
        void queryClient.invalidateQueries({ queryKey: tvKeys.lineup(profileId) }),
    });
  });
  const state: LiveState = useSyncExternalStore(controller.subscribe, controller.getState);

  const channelRef = useRef(liveChannelId);
  useEffect(() => {
    channelRef.current = liveChannelId;
  });
  useEffect(() => {
    if (liveChannelId === undefined) {
      // Not known yet. A session of the channel the viewer left is not kept for good.
      if (pageChannelId !== undefined) controller.unsettled(pageChannelId);
      return;
    }
    if (liveChannelId === null) controller.leave();
    else controller.watch(liveChannelId);
  }, [controller, liveChannelId, pageChannelId]);

  useEffect(() => {
    const offEnded = onTVSessionEnded((sessionId, reason) =>
      controller.sessionEnded(sessionId, reason),
    );
    // A closing tab, a navigation away, or a page set aside for back and
    // forward: the stop is sent so that it can outlive the page. A page that
    // comes back from being set aside starts again.
    const onPageHide = () => controller.leave({ keepalive: true });
    const onPageShow = (event: PageTransitionEvent) => {
      if (event.persisted && channelRef.current) controller.watch(channelRef.current);
    };
    const onOnline = () => controller.networkBack();
    window.addEventListener("online", onOnline);
    window.addEventListener("pagehide", onPageHide);
    window.addEventListener("pageshow", onPageShow);
    return () => {
      offEnded();
      window.removeEventListener("online", onOnline);
      window.removeEventListener("pagehide", onPageHide);
      window.removeEventListener("pageshow", onPageShow);
      controller.leave();
    };
  }, [controller]);

  return { state, controller };
}
