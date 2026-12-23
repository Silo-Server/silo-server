import { useMemo } from "react";

import type { DiscoverBrandCard } from "@/api/types";
import { useAdminUsers } from "@/hooks/queries/admin/users";
import { useDiscoverNetworks, useDiscoverStudios } from "@/hooks/queries/useRequests";
import { useT } from "@/i18n";

import type { ConditionLookups } from "./RequestRuleConditions";
import type { RoutingNames } from "./requestRoutingModel";

/** TMDB ID → name. Networks and studios get one map each: their IDs overlap. */
function brandMap(brands: readonly DiscoverBrandCard[] | undefined): Map<number, string> {
  return new Map(
    (brands ?? [])
      .filter((brand) => brand.tmdb_id)
      .map((brand) => [brand.tmdb_id!, brand.display_name]),
  );
}

/**
 * What a rule's conditions are picked from, and named by: accounts, and the
 * curated networks and studios.
 */
export function useRuleLookups(
  /** The saved request switch; undefined until the settings have loaded. */
  requestsEnabled: boolean | undefined,
): { names: RoutingNames; lookupsFor: (mediaType: string) => ConditionLookups } {
  const t = useT();
  const users = useAdminUsers();
  // The curated networks and studios come from the requesters' discover API,
  // which answers only while requests are on (and refuses with a 409 when
  // they are off, which asking again does not change).
  const brandsReadable = requestsEnabled === true;
  const networks = useDiscoverNetworks({ enabled: brandsReadable, retry: false });
  const studios = useDiscoverStudios({ enabled: brandsReadable, retry: false });

  const names = useMemo(
    () => ({
      users: new Map((users.data ?? []).map((user) => [user.id, user.username])),
      networks: brandMap(networks.data),
      studios: brandMap(studios.data),
    }),
    [users.data, networks.data, studios.data],
  );

  function lookupsFor(mediaType: string): ConditionLookups {
    const brands = mediaType === "series" ? networks : studios;
    return {
      users: users.data ?? [],
      brands: brands.data ?? [],
      brandsHint:
        requestsEnabled === false
          ? t("web.admin.settings.requests.routing.brandsNeedRequests")
          : brands.isError
            ? t("web.admin.settings.requests.routing.brandsFailed", { media_type: mediaType })
            : undefined,
    };
  }

  return { names, lookupsFor };
}
