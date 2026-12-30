import { useQuery } from "@tanstack/react-query";
import { useEffect, useState } from "react";

import { v2 } from "@/api/v2/request";
import { cleanMDBListLink, isMDBListLink } from "@/lib/collections/synced";
import { collectionKeys } from "./keys";

/** How long a pasted link must stay unchanged before the server checks it. */
const SETTLE_MS = 400;

/**
 * Whether a server collection following a pasted MDBList link syncs only with
 * an MDBList API key the server lacks (a private list, or a list of episodes
 * or seasons). It asks once the link stops changing, only for a list link and
 * only while `enabled`; until the answer, and while its latest check failed,
 * it says no.
 */
export function useMDBListLinkNeedsKey(link: string, enabled: boolean): boolean {
  const cleaned = cleanMDBListLink(link);
  const checkable = enabled && isMDBListLink(cleaned) ? cleaned : "";
  const [settled, setSettled] = useState("");
  useEffect(() => {
    if (!checkable) return;
    const timer = setTimeout(() => setSettled(checkable), SETTLE_MS);
    return () => clearTimeout(timer);
  }, [checkable]);
  const query = useQuery({
    queryKey: collectionKeys.mdblistLinkCheck(settled),
    queryFn: ({ signal }) =>
      v2("GET /api/v2/admin/collections/mdblist/link", { query: { url: settled }, signal }),
    enabled: settled !== "" && settled === checkable,
    staleTime: 5 * 60_000,
    // Forget the answer once the editor closes: the admin may be off saving
    // or clearing the server's key, which changes it.
    gcTime: 0,
    retry: false,
  });
  return (
    settled !== "" && settled === checkable && query.isSuccess && query.data.needs_api_key === true
  );
}
