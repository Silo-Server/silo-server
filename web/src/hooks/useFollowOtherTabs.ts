import { useEffect } from "react";
import { captureSessionIdentity, getAccessToken, isSessionIdentityCurrent } from "@/api/client";
import { isSameLoginSession } from "@/api/sessionToken";
import { v2, V2ProblemError } from "@/api/v2/request";
import { changedProfileEpoch, keepProfileChoiceIn, storage } from "@/utils/storage";

/**
 * Moves this tab to the browser's stored session when another tab signs in or
 * out, or starts or ends viewing as a user, and this tab can't go on with its
 * own session.
 *
 * Another tab's sign-out always moves it, and so does a sign-in while this tab
 * is signed out. When both have a session, this one may still be good: viewing
 * as a user keeps the administrator's session. Following would then end a
 * playing video for nothing, so the server is asked, and only its refusal
 * moves the tab. Until then the tab keeps its own account and profile.
 *
 * The epoch is the last thing the other tab writes, so nothing here acts on
 * half of its change. Following starts a new epoch only when it restores the
 * administrator's session or gives up on it, and a tab with no session ignores
 * a sign-out, so tabs do not keep setting each other off.
 *
 * The browser sends storage events only to other tabs, and a page in the
 * back-forward cache may miss them, so the epoch is also compared when the page
 * is shown or hidden.
 */
export function useFollowOtherTabs(followBrowserSession: () => void): void {
  useEffect(() => {
    let disposed = false;
    // The epoch the server was already asked about, so it is asked once.
    let askedEpoch: string | null = null;

    const check = async () => {
      const epoch = changedProfileEpoch();
      if (epoch === null || epoch === askedEpoch) return;
      const askedToken = getAccessToken();
      const storedToken = storage.get(storage.KEYS.REFRESH_TOKEN);
      if (askedToken === null && storedToken === null) return;
      if (askedToken === null || storedToken === null) {
        followBrowserSession();
        return;
      }

      askedEpoch = epoch;
      const session = captureSessionIdentity();
      // This tab's own session is the stored one again once viewing as a user
      // ends. Any other stored refresh token is the other tab's: an access token
      // that ran out must not be renewed from it.
      const ownSessionStored = isSameLoginSession(askedToken, storedToken);
      try {
        await v2("GET /api/v2/account/me", { retryAuthentication: ownSessionStored });
        // Not for an answer overtaken by a check of a newer epoch.
        const latest = !disposed && askedEpoch === epoch && isSessionIdentityCurrent(session);
        if (ownSessionStored && latest) keepProfileChoiceIn(epoch);
      } catch (error) {
        if (disposed || !isSessionIdentityCurrent(session)) return;
        const refused = error instanceof V2ProblemError && error.status === 401;
        if (refused && getAccessToken() === askedToken) {
          followBrowserSession();
        } else if (askedEpoch === epoch) {
          // No answer about the session, or one about a token this tab has
          // renewed since: the next event asks again.
          askedEpoch = null;
        }
      }
    };

    const onChange = () => void check();
    // For a change between this page reading storage and listening here.
    onChange();
    window.addEventListener("storage", onChange);
    window.addEventListener("pageshow", onChange);
    document.addEventListener("visibilitychange", onChange);
    return () => {
      disposed = true;
      window.removeEventListener("storage", onChange);
      window.removeEventListener("pageshow", onChange);
      document.removeEventListener("visibilitychange", onChange);
    };
  }, [followBrowserSession]);
}
