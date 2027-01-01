import { useEffect } from "react";
import { useBlocker } from "react-router";

import { LeaveDialog } from "@/components/LeaveDialog";
import { useT } from "@/i18n";

/**
 * Asks before the page is left while it shows recovery codes, or waits for the
 * answer that carries them: the server sends them only once.
 */
export function KeepCodesGuard({ holding }: { holding: boolean }) {
  const t = useT();
  useEffect(() => {
    if (!holding) return;
    const ask = (event: BeforeUnloadEvent) => event.preventDefault();
    window.addEventListener("beforeunload", ask);
    return () => window.removeEventListener("beforeunload", ask);
  }, [holding]);
  // Back, Forward and links don't unload the page, so the router asks too.
  const leave = useBlocker(
    ({ currentLocation, nextLocation }) =>
      holding && currentLocation.pathname !== nextLocation.pathname,
  );
  return <LeaveDialog blocker={leave} description={t("web.settings.twoStep.codes.leave")} />;
}
