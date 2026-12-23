import { useEffect } from "react";
import { useLocation } from "react-router";
import { useAuth } from "@/hooks/useAuth";
import { personId } from "@/lib/pageOwner";

// Module state rather than React state: the app shell is mounted per route
// branch, so entering settings mounts a fresh shell that has to read what the
// previous one saw.
let returnPath: { path: string; person: string | null } | undefined;

/**
 * Where the settings sidebar's back link goes: the last page the app shell
 * showed outside settings, so leaving settings lands back on the title it was
 * opened from. Falls back to `fallback` when settings was the first page
 * loaded, or when that page was someone else's.
 */
export function useSettingsReturnPath(inSettings: boolean, fallback: string): string {
  const location = useLocation();
  const here = `${location.pathname}${location.search}`;
  const { user, profile } = useAuth();
  const person = personId(user, profile);

  useEffect(() => {
    if (!inSettings) returnPath = { path: here, person };
  }, [here, inSettings, person]);

  return returnPath?.person === person ? returnPath.path : fallback;
}
