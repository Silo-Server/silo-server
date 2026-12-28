import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import {
  formResult,
  json,
  record,
  systemStatus,
  titlesRoute,
  RequestTestApp,
  requestServer,
} from "@/components/requests/requestSystem.test-support";
import { useRequestAction } from "@/hooks/useRequestAction";
import { useSeasonRequest } from "./useRequests";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function renderSeason() {
  const server = requestServer({
    "GET /capabilities/unavailable-episodes": () =>
      json({ state: "available", allowed: true, revision: "1" }),
    "GET /catalog/items/season-2/request-state": () =>
      json({
        state: "requestable",
        season_number: 2,
        request: {
          media_type: "series",
          tmdb_id: 1416,
          title: "Series",
          catalog_season_id: "season-2",
          seasons: [2],
        },
      }),
    "POST /request-system/actions": (body) =>
      json((body as { preview?: boolean }).preview ? formResult([]) : { result: "done" }),
  });
  const hook = renderHook(
    (shown: number) =>
      useSeasonRequest(
        { content_id: "season-2", series_id: "series", season_number: shown },
        undefined,
        true,
        useRequestAction(),
      ),
    { wrapper: RequestTestApp, initialProps: 1 },
  );
  return { server, ...hook };
}

it("requests the season shown through the plugin, never the whole series or a renumbered season", async () => {
  const { result, rerender, server } = renderSeason();
  await waitFor(() =>
    expect(server.sent("GET /catalog/items/season-2/request-state")).toHaveLength(1),
  );
  expect(result.current.kind).toBe("none");
  rerender(2);
  await waitFor(() => expect(result.current.kind).toBe("requestable"));
  const current = result.current;
  act(() => {
    if (current.kind === "requestable") {
      current.request();
      current.request();
    }
  });
  await waitFor(() => expect(server.actions()).toHaveLength(2));
  const [preview, submit] = server.actions();
  expect(preview).toMatchObject({
    preview: true,
    media_type: "series",
    tmdb_id: 1416,
    catalog_season_id: "season-2",
    seasons: [2],
  });
  expect(submit).toMatchObject({
    kind: "create",
    tmdb_id: 1416,
    catalog_season_id: "season-2",
    seasons: [2],
  });
  expect(submit?.submission_id).toBeTruthy();
  expect(server.sent("POST /requests")).toEqual([]);
});

it("ties follows on a missing episode to the displayed season and its catalog mapping", async () => {
  let following = false;
  const server = requestServer({
    "GET /capabilities/unavailable-episodes": () =>
      json({ state: "available", allowed: true, revision: "1" }),
    "GET /requests/status": () =>
      json({ requests_enabled: true, allowed: true, follow_supported: true }),
    "GET /request-system/status": () => json(systemStatus()),
    "GET /catalog/items/season-2/request-state": () =>
      json({
        state: "requested",
        season_number: 2,
        tmdb_id: 1416,
        requested_by_viewer: false,
        following,
      }),
    "POST /request-system/titles": titlesRoute({
      1416: {
        records: [
          record({ mine: false, id: undefined, media_type: "series", tmdb_id: 1416, seasons: [2] }),
        ],
      },
    }),
    "PUT /requests/follows/series/1416": () => {
      following = true;
      return json({ following });
    },
  });
  const { result } = renderHook(
    () =>
      useSeasonRequest(
        { content_id: "season-2", series_id: "series", season_number: 2 },
        undefined,
        true,
        useRequestAction(),
      ),
    { wrapper: RequestTestApp },
  );
  await waitFor(() => expect(result.current.kind).toBe("followable"));
  const current = result.current;
  act(() => {
    if (current.kind === "followable") {
      current.onToggle();
      current.onToggle();
    }
  });
  await waitFor(() =>
    expect(result.current).toMatchObject({ kind: "followable", following: true, pending: false }),
  );
  const writes = server.calls.filter((c) => c.route === "PUT /requests/follows/series/1416");
  expect(writes).toHaveLength(1);
  expect(writes[0]?.url.searchParams.get("catalog_season_id")).toBe("season-2");
});
