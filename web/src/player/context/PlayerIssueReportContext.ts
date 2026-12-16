import { createContext, useContext } from "react";

import type { PlayerProblemReportContext } from "../types";

/**
 * Opens the host's issue report for what is playing, provided by a host that
 * takes reports for it. Without one the player offers no "Report an issue".
 */
export const PlayerIssueReportContext = createContext<
  ((context: PlayerProblemReportContext) => void) | undefined
>(undefined);

export function usePlayerIssueReport():
  | ((context: PlayerProblemReportContext) => void)
  | undefined {
  return useContext(PlayerIssueReportContext);
}
