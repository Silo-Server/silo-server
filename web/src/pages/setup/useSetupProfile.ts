import { useEffect } from "react";
import { useQuery } from "@tanstack/react-query";

import { listProfiles } from "@/hooks/queries/profiles";
import { useAuth } from "@/hooks/useAuth";

export type SetupProfileState = "loading" | "error" | "missing" | "locked" | "ready";

/**
 * Puts setup on the account's main profile. Only that profile has admin powers
 * (lib/permissions.ts), so another one that happens to be open or selected
 * can't stand in for it: every settings and library request would be refused.
 */
export function useSetupProfile() {
  const { user, profile, selectProfile } = useAuth();
  const profiles = useQuery({
    queryKey: ["setup", "profiles", user?.id],
    queryFn: () => listProfiles().then((page) => page.profiles),
    enabled: user != null,
    retry: 1,
  });
  const main = profiles.data?.find((entry) => entry.is_primary);
  const onMain = profile?.is_primary === true;

  useEffect(() => {
    if (!onMain && main && !main.has_pin) selectProfile(main);
  }, [onMain, main, selectProfile]);

  let state: SetupProfileState = "loading";
  if (onMain) state = "ready";
  else if (profiles.isError) state = "error";
  else if (profiles.data && !main) state = "missing";
  else if (main?.has_pin) state = "locked";

  return { state, retry: () => void profiles.refetch() };
}
