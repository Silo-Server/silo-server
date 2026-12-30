import { useEffect, useMemo, useState, type ReactNode } from "react";
import {
  captureProfileRequestContext,
  getAccessToken,
  getAuthContextVersion,
  getDeviceHeaders,
  refreshAuthentication,
} from "@/api/client";
import { PlayerConfigProvider, type PlayerConfig } from "@/player/context/PlayerConfigContext";

/** Credentials for the profile active now, which keep naming it after a switch. */
function bindActiveProfile(): Required<Pick<PlayerConfig, "getProfileId" | "getProfileToken">> {
  const started = captureProfileRequestContext();
  const profileId = started?.profileId ?? null;
  let profileToken = started?.profileToken ?? null;
  return {
    getProfileId: () => profileId,
    getProfileToken: () => {
      // The profile can verify its PIN again mid-playback, which replaces its
      // proof. Another profile's proof never does.
      const active = captureProfileRequestContext();
      if (active && active.profileId === profileId) profileToken = active.profileToken;
      return profileToken;
    },
  };
}

/**
 * Supplies the player with this app's credentials, for the profile active when
 * it mounts. Mount it with the player: choosing another profile unmounts the
 * player only after the new one is active, and its last progress report and
 * stop must still go out as the profile that was playing.
 */
export function PlaybackConfigProvider({
  onSessionStopped,
  children,
}: Pick<PlayerConfig, "onSessionStopped"> & { children: ReactNode }) {
  const [profile] = useState(bindActiveProfile);
  // Saving a new PIN installs a new proof and re-renders the app. Read it then:
  // a paused audiobook sends nothing that would pick it up before a switch.
  useEffect(() => {
    profile.getProfileToken();
  });
  const config = useMemo<PlayerConfig>(
    () => ({
      apiBaseUrl: "/api/v2",
      getAccessToken,
      ...profile,
      getDeviceHeaders,
      refreshToken: refreshAuthentication,
      getAuthContext: getAuthContextVersion,
      onSessionStopped,
    }),
    [onSessionStopped, profile],
  );
  return <PlayerConfigProvider config={config}>{children}</PlayerConfigProvider>;
}
