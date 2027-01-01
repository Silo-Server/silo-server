import { useEffect } from "react";
import { useLocation, useNavigationType } from "react-router";

import { revealSetting, settingToReveal } from "@/lib/settingReveal";

/**
 * Shows the setting a search result asked for. Each shell with settings pages
 * mounts it once. Back, Forward and reload return to where the page was left.
 */
export function useRevealSetting() {
  const location = useLocation();
  const navigationType = useNavigationType();

  useEffect(() => {
    const labels = navigationType === "POP" ? null : settingToReveal(location.state);
    const root = document.getElementById("main-content");
    if (!labels || !root) return;
    return revealSetting(root, labels);
    // The key changes on every navigation, also to the setting already shown.
  }, [location.key, location.state, navigationType]);
}
