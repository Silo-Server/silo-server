import type { SeasonRequest } from "@/hooks/queries/useRequests";
import { usePluginTitle, useRequestSystemStatus } from "@/hooks/queries/useRequestSystem";
import type { RequestActionControls } from "@/hooks/useRequestAction";
import { useT } from "@/i18n";
import type { RequestActionTarget } from "@/lib/requestActions";
import { coversSeason, isOpenRecord, recordText } from "@/lib/requestSystem";

/**
 * A season's request as its missing episode cards show it while a plugin runs
 * requests: asking for the season opens the plugin's form, and a season under
 * way reads in the plugin's words. Its requests have no followers. With the
 * built-in system, `request` comes back as it is.
 */
export function usePluginSeasonRequest(
  request: SeasonRequest,
  season: number | null | undefined,
  controls: Pick<RequestActionControls, "request" | "isPending"> | undefined,
): SeasonRequest {
  const t = useT();
  const tmdbID = "tmdbID" in request ? (request.tmdbID ?? 0) : 0;
  const enabled = tmdbID > 0;
  // As for the season's own request: opening a page reads the status it has.
  const active =
    useRequestSystemStatus({ enabled, refetchOnMount: false }).data?.active === true && enabled;
  const title = usePluginTitle(
    { media_type: "series", tmdb_id: tmdbID },
    { enabled, refetchStatus: false },
  );
  if (request.kind === "requestable" && request.body && controls) {
    const target: RequestActionTarget = {
      type: "create",
      mediaType: "series",
      tmdbID: request.body.tmdb_id,
      title: request.body.title ?? "",
      seasons: request.body.seasons ?? undefined,
    };
    return {
      ...request,
      pending: request.pending || controls.isPending(target),
      request: () => controls.request(target, request.request),
    };
  }
  if (!active || (request.kind !== "requested" && request.kind !== "followable")) return request;
  const record = title?.records.find(
    (one) => isOpenRecord(one) && (season == null || coversSeason(one, season)),
  );
  if (record) return { kind: "requested", label: recordText(t, record) };
  // Whose request it is isn't known yet, and only the built-in system's can be followed.
  return title ? request : { kind: "requested" };
}
