import { useQuery } from "@tanstack/react-query";
import { readWatchTogetherCapabilities } from "@/api/v2/watchTogetherCapabilities";

function usePartyCapabilities(enabled: boolean) {
  const { data } = useQuery({
    queryKey: ["watch-party", "capabilities"],
    queryFn: readWatchTogetherCapabilities,
    enabled,
    staleTime: 60_000,
    retry: false,
  });
  return enabled ? data : undefined;
}

/** Keep established rooms usable while the optional capability is loading. */
export function usePartyUpgrades(enabled: boolean) {
  const data = usePartyCapabilities(enabled);
  return !!(data?.party_upgrades === true && data.allowed);
}

/** Whether this account may invite people without an account to a party it hosts. */
export function useGuestInvitesAllowed(enabled: boolean) {
  return usePartyCapabilities(enabled)?.guest_invites === true;
}
