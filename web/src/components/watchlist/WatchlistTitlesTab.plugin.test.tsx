import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { WatchlistTitle } from "@/api/v2/watchlistTitles";
import {
  field,
  formResult,
  json,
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

it("holds the other cards' buttons while one request is asked about", async () => {
  vi.stubGlobal("matchMedia", () => ({
    matches: false,
    addEventListener() {},
    removeEventListener() {},
  }));
  let answer = (_form: Response) => {};
  requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    "POST /request-system/titles": titlesRoute({}),
    "POST /request-system/actions": () => new Promise<Response>((resolve) => (answer = resolve)),
  });
  render(
    <RequestTestApp>
      <WatchlistTitlesTab
        titles={[title(1), title(2)]}
        isLoading={false}
        isError={false}
        onRetry={() => {}}
        watchlistRequests={false}
      />
    </RequestTestApp>,
  );
  const second = () => screen.getByRole("button", { name: /^Request Movie 2/ });
  fireEvent.click(await screen.findByRole("button", { name: /^Request Movie 1/ }));
  await waitFor(() => expect(second()).toBeDisabled());
  answer(json(formResult([field({ id: "note" })])));
  await screen.findByRole("dialog");
  await waitFor(() =>
    expect(screen.getByRole("button", { name: /^Request Movie 2/, hidden: true })).toBeEnabled(),
  );
});
