import { useEffect, useRef } from "react";
import { useNavigate } from "react-router";
import { sessionFromTokenPair } from "@/api/v2/account";
import { v2, V2ProblemError } from "@/api/v2/request";
import { useAuth } from "@/hooks/useAuth";
import { sanitizeAuthRedirect } from "@/lib/authRedirect";
import { useT } from "@/i18n";

/**
 * A failed completion goes back to the login page with a reason= code the
 * page explains. With error= set the page never redirects to the provider
 * on its own, so a completion that keeps failing cannot loop.
 */
function loginFailureHref(reason: string) {
  return `/login?error=oauth_failed&reason=${reason}`;
}

export default function OAuthComplete() {
  const navigate = useNavigate();
  const { completeLogin } = useAuth();
  const t = useT();
  // The code is single use and leaves the address bar once read, so the
  // completion runs once; only leaving the page abandons it.
  const started = useRef(false);
  const unmounted = useRef(false);
  useEffect(
    () => () => {
      unmounted.current = true;
    },
    [],
  );

  useEffect(() => {
    if (started.current) return;
    started.current = true;
    const code = new URLSearchParams(window.location.search).get("code");
    if (!code) {
      // Reached without the server's redirect, e.g. reloaded after use.
      navigate(loginFailureHref("state_invalid"), { replace: true });
      return;
    }
    window.history.replaceState(null, "", window.location.pathname);

    void (async () => {
      try {
        const completion = await v2("POST /api/v2/auth/oauth/complete", { body: { code } });
        if (unmounted.current) return;
        // With no address asked for, on to the profile step: it knows which
        // page the chosen profile left. Home would open without looking.
        const asked = sanitizeAuthRedirect(completion.next);
        completeLogin(sessionFromTokenPair(completion));
        navigate(asked && asked !== "/" ? asked : "/profiles", { replace: true });
      } catch (err) {
        if (unmounted.current) return;
        // The completion code lives 60 seconds and works once; the server
        // refusing it means it expired or was already used. Nothing of this
        // sign-in is stored yet: a stored session is another tab's.
        const reason = err instanceof V2ProblemError ? "session_expired" : "login_failed";
        navigate(loginFailureHref(reason), { replace: true });
      }
    })();
  }, [completeLogin, navigate]);

  return (
    <div className="auth-shell">
      <div
        className="border-primary h-8 w-8 animate-spin rounded-full border-b-2"
        role="status"
        aria-label={t("web.auth.oauth.signingIn")}
      />
    </div>
  );
}
