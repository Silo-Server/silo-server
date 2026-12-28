import { useEffect } from "react";

import { useOptionalAuth } from "@/hooks/useAuth";
import { useProfiles } from "@/hooks/queries/profiles";
import {
  HUB_REQUESTS,
  useMyMediaRequests,
  useRequestFeatureStatus,
  useRequestsPerson,
} from "@/hooks/queries/useRequests";
import { requestsEntryHint } from "@/utils/storage";

export interface CanRequestState {
  discoveryEnabled: boolean;
  /**
   * True while we cannot yet decide if discovery is on — feature status
   * is still loading. Consumers should suppress empty-state UI in this
   * window to avoid a flash before the request section appears.
   */
  isResolving: boolean;
  submitDisabledReason: string | null;
}

/**
 * Whether the viewer can request the seasons a series in the library is
 * missing. The server allows it only while no download server takes series,
 * since router plugins cannot receive seasons yet.
 */
export function useMissingSeasonsRequestable(enabled: boolean): boolean {
  // The shell's sidebar keeps the status fresh; opening a series page reads
  // what it has rather than fetching again.
  const { access, status } = useRequestsAccess({ enabled, refetchOnMount: false });
  const data = status.data;
  return (
    enabled && access === "allowed" && Boolean(data?.allowed && data.missing_seasons_requestable)
  );
}

/**
 * What the server has confirmed about the active profile's requests:
 * `unknown` until it answers, `off` while the server has requests turned off,
 * and `blocked` for a profile the household manager keeps to the requests it
 * already made. An account that may not request still browses, so it is
 * `allowed` here.
 */
export type RequestsAccess = "unknown" | "off" | "blocked" | "allowed";

function statusAccess(status: ReturnType<typeof useRequestFeatureStatus>["data"]): RequestsAccess {
  if (!status) return "unknown";
  if (!status.requests_enabled) return "off";
  // `allowed` is false for a refused account and a blocked profile alike.
  // Only the block also takes away the titles outside the library. A server
  // running requests without the watchlist would report those titles missing
  // for everyone, and a refused account would then read as blocked; Silo
  // always wires the two together.
  return status.allowed || status.watchlist_titles_supported ? "allowed" : "blocked";
}

export function useRequestsAccess(options?: Parameters<typeof useRequestFeatureStatus>[0]) {
  const auth = useOptionalAuth();
  const profileId = auth?.profile?.id;
  const profiles = useProfiles({
    enabled: Boolean(auth?.user && profileId && options?.enabled !== false),
  });
  const status = useRequestFeatureStatus(options);
  const access = statusAccess(status.data);
  const active = profiles.data.find((profile) => profile.id === profileId);
  const observed = status.data?.observedProfile;
  const blockVersion = active && profiles.requestBlocks?.[active.id];

  // Use only a newly confirmed household record for the selected profile.
  // A fresh status can supersede the record already present when it was read.
  const hasNewerBlock =
    access === "allowed" &&
    active &&
    blockVersion &&
    observed &&
    profiles.dataUpdatedAt >= observed.readStartedAt &&
    Date.parse(blockVersion) > Date.parse(observed.updatedAt);
  const awaitingUnblock =
    hasNewerBlock &&
    active.requests_allowed !== false &&
    Date.parse(active.updated_at) > Date.parse(blockVersion);
  const { fetchStatus, isError, refetch } = status;
  const enabled = options?.enabled !== false;
  useEffect(() => {
    if (enabled && awaitingUnblock && fetchStatus === "idle" && !isError) {
      void refetch({ cancelRefetch: false });
    }
  }, [awaitingUnblock, enabled, fetchStatus, isError, refetch]);

  let effectiveAccess = access;
  if (hasNewerBlock) effectiveAccess = awaitingUnblock ? "unknown" : "blocked";
  return { access: effectiveAccess, status };
}

/**
 * Whether the sidebar lists Requests. While access is unknown the entry stays
 * as this person last had it in this browser, so it neither arrives late nor
 * moves the items below it. The request pages check access for themselves.
 */
export function useRequestsEntryShown(): boolean {
  const person = useRequestsPerson();
  // The sidebar stays mounted, so like its household list both reads refetch
  // on focus when stale: a change the events socket missed, or a read that
  // failed, would otherwise last until a reload.
  const { access } = useRequestsAccess({ refetchOnWindowFocus: true });
  // A profile blocked from requests keeps the hub only to see and cancel the
  // requests it made itself, so the entry shows only when it has some. For
  // such a profile the server lists only its own requests.
  const blockedProfile = access === "blocked";
  const ownRequests = useMyMediaRequests(HUB_REQUESTS, {
    blockedProfile,
    enabled: blockedProfile,
    pollDownloads: false,
    refetchOnWindowFocus: true,
  }).data;

  let answer: boolean | undefined;
  if (blockedProfile) answer = ownRequests && ownRequests.length > 0;
  else if (access !== "unknown") answer = access === "allowed";

  useEffect(() => {
    if (answer !== undefined) requestsEntryHint.set(person, answer);
  }, [person, answer]);
  return answer ?? requestsEntryHint.get(person);
}

export function useCanRequest(): CanRequestState {
  const { access, status } = useRequestsAccess();
  const auth = useOptionalAuth();
  const discoveryEnabled = access === "allowed" && Boolean(auth?.profile?.id);
  const isResolving = access === "unknown" && status.isFetching;

  return {
    discoveryEnabled,
    isResolving,
    submitDisabledReason: null,
  };
}
