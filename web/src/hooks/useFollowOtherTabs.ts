import { useEffect } from "react";
import { captureSessionIdentity, getAccessToken, isSessionIdentityCurrent } from "@/api/client";
import { v2, V2ProblemError } from "@/api/v2/request";
import { changedProfileEpoch, storage } from "@/utils/storage";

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
      const signedIn = getAccessToken() !== null;
      const sessionStored = storage.get(storage.KEYS.REFRESH_TOKEN) !== null;
      if (!signedIn && !sessionStored) return;
      if (!signedIn || !sessionStored) {
        followBrowserSession();
        return;
      }

      askedEpoch = epoch;
      const session = captureSessionIdentity();
      const askedToken = getAccessToken();
      try {
        // Not refreshed on a 401: the stored refresh token is the other tab's.
        await v2("GET /api/v2/account/me", { retryAuthentication: false });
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
