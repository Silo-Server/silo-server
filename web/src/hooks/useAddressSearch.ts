import { useCallback, useEffect, useState } from "react";
import { useLocation, useSearchParams } from "react-router";
import { useTVProfileId } from "@/hooks/queries/tv";
import { cappedSearch } from "@/lib/tv/search";

/** The address follows the search box after this pause in typing. */
const SETTLE_MS = 250;

/**
 * The address's parameters, and a change of them on the entry the page is on.
 * It keeps what that entry was told, as where a channel beside it was opened
 * from, and notes whose choices these are (`WatchEntryState`).
 */
export function useAddressParams() {
  const [params, setParams] = useSearchParams();
  const { state } = useLocation();
  const profile = useTVProfileId();
  const change = useCallback(
    (next: Parameters<typeof setParams>[0]) =>
      setParams(next, { replace: true, state: { ...state, profile } }),
    [profile, setParams, state],
  );
  return [params, change] as const;
}

/**
 * What the search box holds, kept in the address (`?q=`) as the group and
 * favorites are: a channel opened from a search leads back to it, and the
 * search can be reloaded and shared. It replaces the entry it is on, so Back
 * does not step through what was typed.
 */
export function useAddressSearch(): [string, (search: string) => void] {
  const [params, setParams] = useAddressParams();
  const inAddress = cappedSearch(params.get("q") ?? "");
  const [search, setSearch] = useState(inAddress);
  const [seen, setSeen] = useState(inAddress);
  // The search last written from here: the address catching up with the box
  // is no news to it, and must not take back what was typed since.
  const [written, setWritten] = useState(inAddress);
  if (seen !== inAddress) {
    setSeen(inAddress);
    if (inAddress !== written) {
      setSearch(inAddress);
      setWritten(inAddress);
    }
  }
  const wanted = search.trim();
  useEffect(() => {
    if (wanted === inAddress) return;
    const timer = setTimeout(
      () => {
        setWritten(wanted);
        setParams((previous) => {
          const next = new URLSearchParams(previous);
          if (wanted) next.set("q", wanted);
          else next.delete("q");
          return next;
        });
      },
      wanted ? SETTLE_MS : 0,
    );
    return () => clearTimeout(timer);
  }, [inAddress, setParams, wanted]);
  return [search, setSearch];
}
