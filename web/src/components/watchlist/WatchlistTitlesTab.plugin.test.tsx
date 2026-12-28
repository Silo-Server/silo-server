import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { RequestSystemActionBody } from "@/api/requestSystem";
import type { WatchlistTitle } from "@/api/v2/watchlistTitles";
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
import WatchlistTitlesTab from "./WatchlistTitlesTab";

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p1" } }),
}));
vi.mock("@/hooks/useOverlayPrefs", async (original) => ({
  ...(await original<object>()),
  useOverlayPrefs: () => ({ prefs: undefined }),
}));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const title = (id: number) =>
  ({
    media_type: "movie",
    tmdb_id: id,
    title: `Movie ${id}`,
    status: "active",
    added_at: "2026-12-01T00:00:00Z",
    request: { requestable: true },
  }) as unknown as WatchlistTitle;

function open(titles = [title(1), title(2)]) {
  vi.stubGlobal("matchMedia", () => ({
    matches: false,
    addEventListener() {},
    removeEventListener() {},
  }));
  render(
    <RequestTestApp>
      <WatchlistTitlesTab
        titles={titles}
        isLoading={false}
        isError={false}
        onRetry={() => {}}
        watchlistRequests={false}
      />
    </RequestTestApp>,
  );
}

it("holds the other cards' buttons while one request is asked about", async () => {
  let answer = (_form: Response) => {};
  requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    "POST /request-system/titles": titlesRoute({}),
    "POST /request-system/actions": () => new Promise<Response>((resolve) => (answer = resolve)),
  });
  open();
  const second = () => screen.getByRole("button", { name: /^Request Movie 2/ });
  fireEvent.click(await screen.findByRole("button", { name: /^Request Movie 1/ }));
  await waitFor(() => expect(second()).toBeDisabled());
  answer(json(formResult([field({ id: "note" })])));
  await screen.findByRole("dialog");
  await waitFor(() =>
    expect(screen.getByRole("button", { name: /^Request Movie 2/, hidden: true })).toBeEnabled(),
  );
});

it("keeps a former TMDB ID's request unless the plugin reports that request closed", async () => {
  requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    "POST /request-system/titles": titlesRoute({
      1: { records: [record({ id: "other", tmdb_id: 1, phase: "ended" })] },
      2: { records: [record({ id: "current", tmdb_id: 2, phase: "ended" })] },
    }),
  });
  const request = { requestable: false, reason: "already_requested", state: "pending" } as const;
  open([
    { ...title(1), request: { ...request, request_id: "former" } },
    { ...title(2), request: { ...request, request_id: "current" } },
    { ...title(3), request: { ...request, state: "processing" } }, // Private request, no ID.
  ]);
  await screen.findByRole("button", { name: /^Request Movie 2/ });
  expect(screen.queryByRole("button", { name: /^Request Movie 1/ })).toBeNull();
  expect(screen.queryByRole("button", { name: /^Request Movie 3/ })).toBeNull();
  expect(screen.getByText("Awaiting approval")).toBeInTheDocument();
});

it("offers more of a requested title when the plugin does, asking only about the card in use", async () => {
  const server = requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    "POST /request-system/titles": titlesRoute({
      1: { records: [record({ tmdb_id: 1, label: "First on its way" })] },
      2: { records: [record({ tmdb_id: 2, label: "Second on its way" })] },
    }),
    "POST /request-system/actions": (body) =>
      (body as RequestSystemActionBody).tmdb_id === 1
        ? json(formResult([field({ id: "version" })]))
        : json({ result: "refused", message: "Already requested" }),
  });
  open();
  await screen.findByText("First on its way");
  await screen.findByText("Second on its way");
  expect(server.actions()).toEqual([]);

  fireEvent.focus(screen.getByRole("link", { name: "Movie 2" }));
  await waitFor(() => expect(server.actions()).toHaveLength(1));
  fireEvent.pointerEnter(screen.getAllByTestId("watchlist-title-card")[0]!);
  expect(await screen.findByRole("button", { name: /^Request Movie 1/ })).toBeEnabled();
  expect(screen.queryByRole("button", { name: /^Request Movie 2/ })).toBeNull();
  expect(server.actions().map((body) => [body.tmdb_id, body.preview])).toEqual([
    [2, true],
    [1, true],
  ]);
});

it("shows plugin progress without combining parts measured in different units", async () => {
  const part = { label: "First", phase: "working", done: 4, total: 10 };
  requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    "POST /request-system/titles": titlesRoute({
      1: {
        records: [record({ tmdb_id: 1, phase: "working", label: "Getting it", parts: [part] })],
      },
      2: {
        records: [
          record({
            tmdb_id: 2,
            phase: "working",
            label: "Getting both",
            parts: [part, { ...part, label: "Second", done: 600, total: 1000 }],
          }),
        ],
      },
    }),
  });
  open();
  await screen.findByText("Getting both");
  const captions = screen.getAllByTestId("watchlist-title-caption");
  expect(captions[0]).toHaveTextContent(/Getting it.*40%/);
  expect(captions[1]).toHaveTextContent(/^Getting both$/);
});
