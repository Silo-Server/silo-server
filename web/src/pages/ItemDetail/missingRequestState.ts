import type { SeasonRequest } from "@/hooks/queries/useRequests";
import type { MissingRequestState } from "./components/UnavailableEpisodeCards";

/** The chip state for a season's request answer; seasonLabel names the season in hints. */
export function missingRequestState(
  request: SeasonRequest,
  seasonLabel: string,
): MissingRequestState {
  switch (request.kind) {
    case "requestable":
      return {
        kind: "requestable",
        seasonLabel,
        pending: request.pending,
        onRequest: request.request,
      };
    case "followable":
      return {
        kind: "followable",
        seasonLabel,
        following: request.following,
        pending: request.pending,
        onToggle: request.toggle,
      };
    default:
      return request;
  }
}
