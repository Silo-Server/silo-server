import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { RequestSystemActionResult } from "@/api/requestSystem";
import {
  field,
  formResult,
  json,
  record,
  RequestTestApp,
  requestServer,
  systemStatus,
  titlesRoute,
} from "@/components/requests/requestSystem.test-support";
import { useRequestMediaDetail } from "@/hooks/queries/useRequests";
import RequestActionBar from "./RequestActionBar";

vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/playback/watchPlaybackContext", async (original) => ({
  ...(await original<object>()),
  useWatchPlaybackController: () => ({}),
}));

function TitlePage() {
  const item = useRequestMediaDetail("movie", 550).data;
  return item ? <RequestActionBar item={item} /> : null;
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("keeps to the plugin's words when it finishes while the page is open", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let current = record({ phase: "working", label: "Fetching it" });
  const server = requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    // As the older operations tell it, from when the page was opened.
    "GET /requests/detail/movie/550": () =>
      json({
        media_type: "movie",
        tmdb_id: 550,
        title: "A Movie",
        availability: "missing",
        recommendations: [],
        request: {
          status: "queued",
          state: "processing",
          requestable: false,
          reason: "already_requested",
          request_id: "record-1",
          requested_by_viewer: true,
        },
      }),
    "POST /request-system/titles": (body) =>
      titlesRoute({ 550: { requestable: false, records: [current] } })(body),
  });
  render(
    <RequestTestApp>
      <TitlePage />
    </RequestTestApp>,
  );
  await screen.findAllByText("Fetching it");
  current = record({ phase: "ended", label: "Could not get it", detail: "Nobody has it" });
  await act(() => vi.advanceTimersByTimeAsync(31_000));
  expect(await screen.findByText("Nobody has it")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Could not get it" })).toBeDisabled();
  expect(screen.queryByText("Processing")).toBeNull();
  // The library may have it now, which only the details say.
  await waitFor(() => expect(server.sent("GET /requests/detail/movie/550")).toHaveLength(2));
});

it.each<{ left: string; answer: RequestSystemActionResult; offered: boolean }>([
  { left: "another version", answer: formResult([field({ id: "version" })]), offered: true },
  { left: "nothing", answer: { result: "refused", message: "Already requested" }, offered: false },
])("offers another request only while the plugin does: $left is left", async (row) => {
  const server = requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    "GET /requests/detail/movie/550": () =>
      json({
        media_type: "movie",
        tmdb_id: 550,
        title: "A Movie",
        availability: "missing",
        recommendations: [],
        request: { requestable: false, reason: "already_requested" },
      }),
    "POST /request-system/titles": titlesRoute({
      550: { records: [record({ label: "", approval: "pending" })] },
    }),
    "POST /request-system/actions": () => json(row.answer),
  });
  render(
    <RequestTestApp>
      <TitlePage />
    </RequestTestApp>,
  );
  // The plugin left the usual words to Silo.
  expect(await screen.findByRole("button", { name: "Waiting for approval" })).toBeDisabled();
  await waitFor(() => expect(server.actions()).toHaveLength(1));
  expect(server.actions()[0]).toMatchObject({ kind: "create", preview: true });
  if (row.offered) await screen.findByRole("button", { name: "Make another request" });
  else {
    await act(async () => {});
    expect(screen.queryByRole("button", { name: "Make another request" })).toBeNull();
  }
});
