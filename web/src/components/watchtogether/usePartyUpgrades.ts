import { useQuery } from "@tanstack/react-query";
import { readWatchTogetherCapabilities } from "@/api/v2/watchTogetherCapabilities";

/** Keep established rooms usable while the optional capability is loading. */
export function usePartyUpgrades(enabled: boolean) {
  const { data } = useQuery({
    queryKey: ["watch-party", "capabilities"],
    queryFn: readWatchTogetherCapabilities,
    enabled,
    staleTime: 60_000,
    retry: false,
  });
  return !!(enabled && data?.party_upgrades === true && data.allowed);
}
