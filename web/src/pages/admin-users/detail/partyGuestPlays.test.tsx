import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { AdminUser } from "@/api/types";
import { setAccessToken, setProfileId } from "@/api/client";
import { useAdminUserLiveSessions } from "@/hooks/queries/admin/userActivity";
import { WatchHistoryCard } from "./activity/WatchHistoryCard";
import { RecentlyWatchedCard } from "./overview/RecentlyWatchedCard";
import { WatchingNowCard } from "./overview/WatchingNowCard";

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: { id: 1, role: "admin" }, profile: { id: "admin" } }),
}));

const play = (id: string, over: object) => ({
  session_id: id,
  user_id: "7",
  username: "sam",
  profile_id: "p1",
  profile_name: "Main",
  media_item_id: "m1",
  media_title: "Harbour Lights",
  media_type: "movie",
  play_method: "direct",
  started_at: "2026-01-01T00:00:00Z",
  ended_at: "2026-01-01T01:00:00Z",
  end_position_seconds: 60,
  duration_seconds: 3600,
  completed: false,
  ...over,
});
const guest = (name: string) => ({
  profile_id: `guest:${name}`,
  profile_name: name,
  watch_party_guest: true,
});

let morePlays = false;

beforeEach(() => {
  morePlays = false;
  setAccessToken("login");
  setProfileId("admin");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string) => {
      const { pathname } = new URL(input, window.location.origin);
      const items = pathname.endsWith("/playback-history")
        ? [play("own", {}), play("theirs", guest("Alex"))]
        : pathname.endsWith("/admin/sessions")
          ? [
              play("live", {
                ...guest("Robin"),
                media_file_id: "1",
                requested_media_file_id: "1",
                position_seconds: 5,
              }),
            ]
          : [];
      return Response.json(
        pathname.endsWith("/watch-summary")
          ? {
              days: 30,
              since: "2026-01-01T00:00:00Z",
              plays: 1,
              completed_plays: 0,
              watched_seconds: 60,
              last_played_at: null,
            }
          : {
              items,
              page:
                morePlays && pathname.endsWith("/playback-history")
                  ? { has_more: true, next_cursor: "next" }
                  : { has_more: false },
            },
      );
    }),
  );
});
afterEach(() => {
  cleanup();
  setAccessToken(null);
  vi.unstubAllGlobals();
});

function Live() {
  return <WatchingNowCard sessions={useAdminUserLiveSessions(7).data ?? []} />;
}

function show(card: React.ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>{card}</MemoryRouter>
    </QueryClientProvider>,
  );
}

it("names guests in the account's history and counts their rows", async () => {
  show(<WatchHistoryCard userId={7} summaryAvailable />);
  await screen.findByText("Main");
  expect(screen.getByRole("cell", { name: "Alex · guest of sam" })).toBeInTheDocument();
  expect(await screen.findByRole("cell", { name: "Robin · guest of sam" })).toBeInTheDocument();
  expect(await screen.findByText("Showing 3 of 3")).toBeInTheDocument();
  expect(screen.getByText(/^1 play /)).toBeInTheDocument();
});

it("gives no total while guests can be on the pages that are left", async () => {
  morePlays = true;
  show(<WatchHistoryCard userId={7} summaryAvailable />);
  await screen.findByRole("cell", { name: "Robin · guest of sam" });
  await screen.findByText(/^1 play /);
  expect(screen.getByText("Showing 3")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Load more" })).toBeInTheDocument();
});

it("names guests under the title on phones, which have no profile column", async () => {
  show(<WatchHistoryCard userId={7} summaryAvailable />);
  await screen.findByText("Main");
  await screen.findAllByText("Robin · guest of sam");
  const underTitle = screen
    .getAllByRole("link", { name: "Harbour Lights" })
    .map((title) => title.parentElement?.querySelector(".sm\\:hidden")?.textContent);
  expect(underTitle).toEqual(["Robin · guest of sam", undefined, "Alex · guest of sam"]);
});

it("names guests in what plays now and what was watched last", async () => {
  show(<Live />);
  expect(await screen.findByText(/^Robin · guest of sam/)).toBeInTheDocument();
  expect(screen.queryByText(/Profile Robin/)).toBeNull();
  cleanup();
  show(<RecentlyWatchedCard user={{ id: 7 } as AdminUser} />);
  expect(await screen.findByText(/^Alex · guest of sam/)).toBeInTheDocument();
});
