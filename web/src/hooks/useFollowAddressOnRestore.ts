import { useEffect } from "react";
import { useNavigate } from "react-router";

/**
 * Going Back can restore a page as it was left, still remembering a query that
 * its address no longer holds (see dropRedirectFromAddress). Follow the address.
 */
export function useFollowAddressOnRestore(): void {
  const navigate = useNavigate();
  useEffect(() => {
    const followAddress = (event: PageTransitionEvent) => {
      if (event.persisted) void navigate({ search: window.location.search }, { replace: true });
    };
    window.addEventListener("pageshow", followAddress);
    return () => window.removeEventListener("pageshow", followAddress);
  }, [navigate]);
}
