import { useEffect } from "react";

import {
  useMyMediaRequests,
  useRequestFeatureStatus,
  useRequestsPerson,
} from "@/hooks/queries/useRequests";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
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
  const status = useRequestFeatureStatus({ enabled, refetchOnMount: false });
  const data = status.data;
  return (
    enabled && Boolean(data?.requests_enabled && data.allowed && data.missing_seasons_requestable)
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

/**
 * Reads the request status alone. The profile's own `requests_allowed` can be
 * out of date: a reload restores it as it was when the profile was chosen,
 * and the household list that corrects it can be slow or fail.
 */
export function useRequestsAccess(): RequestsAccess {
  const status = useRequestFeatureStatus({ refetchOnWindowFocus: true }).data;
  if (!status) return "unknown";
  if (!status.requests_enabled) return "off";
  // `allowed` is false for a refused account and a blocked profile alike.
  // Only the block also takes away the titles outside the library.
  return status.allowed || status.watchlist_titles_supported ? "allowed" : "blocked";
}

/**
 * Whether the sidebar lists Requests. While access is unknown the entry stays
 * as this person last had it in this browser, so it neither arrives late nor
 * moves the items below it. The request pages check access for themselves.
 */
export function useRequestsEntryShown(): boolean {
  const person = useRequestsPerson();
  const access = useRequestsAccess();
  // A profile blocked from requests keeps the hub only to see and cancel the
  // requests it made itself, so the entry shows only when it has some. For
  // such a profile the server lists only its own requests.
  const ownRequests = useMyMediaRequests(
    { limit: 1 },
    { enabled: access === "blocked", pollDownloads: false },
  ).data;

  let answer: boolean | undefined;
  if (access === "blocked") answer = ownRequests && ownRequests.length > 0;
  else if (access !== "unknown") answer = access === "allowed";

  useEffect(() => {
    if (answer !== undefined) requestsEntryHint.set(person, answer);
  }, [person, answer]);
  return answer ?? requestsEntryHint.get(person);
}

export function useCanRequest(): CanRequestState {
  const status = useRequestFeatureStatus();
  const { profile } = useCurrentProfile();
  const discoveryEnabled =
    Boolean(status.data?.requests_enabled) &&
    Boolean(profile?.id) &&
    profile?.requests_allowed !== false;
  const isResolving = status.isLoading;

  return {
    discoveryEnabled,
    isResolving,
    submitDisabledReason: null,
  };
}
