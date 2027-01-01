import { useEffect, useMemo } from "react";

import type { TVHomeRow } from "@/api/v2/tvHomeRows";
import { useLiveTVAvailable, useTVProfileId } from "@/hooks/queries/tv";
import { useTVHomeRows } from "@/hooks/queries/tvHomeRows";
import { homeOnNowHint, type OnNowPlace } from "@/utils/storage";

const NONE: readonly TVHomeRow[] = [];

/**
 * The On Now rows of the profile's Home. They are read only when it may have
 * some: none is read for a profile without live TV, or one the capabilities
 * say has none.
 *
 * Until that is known, the places where rows with cards stood last time in
 * this browser, so what comes after them does not move when they come. A
 * profile that had none has nothing held.
 */
export function useHomeOnNowRows(): {
  items: readonly (TVHomeRow | OnNowPlace)[];
  isPending: boolean;
} {
  const profileId = useTVProfileId();
  const liveTV = useLiveTVAvailable();
  const mayHaveRows = liveTV.available && liveTV.homeRows;
  const read = useTVHomeRows({ enabled: mayHaveRows });
  const held = useMemo(() => homeOnNowHint.get(profileId), [profileId]);
  // Undefined while it is not known, and when it could not be read.
  let rows: readonly TVHomeRow[] | undefined;
  if (mayHaveRows) rows = read.data?.items;
  else if (!liveTV.isPending && !liveTV.isError) rows = NONE;
  useEffect(() => {
    if (rows) homeOnNowHint.keepOnly(profileId, rows);
  }, [profileId, rows]);
  const isPending = profileId !== null && (liveTV.isPending || (mayHaveRows && read.isPending));
  return { items: rows ?? (isPending ? held : NONE), isPending };
}
