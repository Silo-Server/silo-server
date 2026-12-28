import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";

export interface CanRequestState {
  discoveryEnabled: boolean;
  /**
   * True while we cannot yet decide if discovery is on — feature status
   * is still loading. Consumers should suppress empty-state UI in this
   * window to avoid a flash before the request section appears.
   */
  isResolving: boolean;
}

/**
 * False when the household manager has blocked the active profile from
 * requests. The server then refuses request discovery and submission for the
 * profile, so its request pages and entry points are hidden.
 */
export function useProfileRequestsAllowed(): boolean {
  const { profile } = useCurrentProfile();
  return profile?.requests_allowed !== false;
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
  };
}
