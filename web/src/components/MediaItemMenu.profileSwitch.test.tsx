import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId } from "@/api/client";
import MediaItemMenu from "./MediaItemMenu";

const mocks = vi.hoisted(() => ({ v2: vi.fn() }));

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));
vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => ({ user: null }) }));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: null, hasSelectedProfile: false }),
}));
vi.mock("@/playback/watchPlaybackContext", () => ({
  useWatchPlaybackController: () => ({ startPlayback: vi.fn() }),
}));

afterEach(() => {
  setAccessToken(null);
  setProfileId(null);
});

it("doesn't show one profile's watchlist write as another profile's state", async () => {
  let finish!: () => void;
  mocks.v2.mockReturnValue(new Promise<void>((resolve) => (finish = resolve)));
  setAccessToken("token");
  setProfileId("profile-a");
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <MediaItemMenu
          contentId="movie-1"
          mediaType="movie"
          userState={{ played: false, is_favorite: false, in_watchlist: false }}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  const toggleMenu = () => fireEvent.click(screen.getByRole("button", { name: "More actions" }));

  toggleMenu();
  fireEvent.click(await screen.findByRole("menuitem", { name: "Add to Watchlist" }));
  await waitFor(() => expect(mocks.v2).toHaveBeenCalled());
  setProfileId("profile-b");
  await act(async () => finish());

  toggleMenu();
  const add = await screen.findByRole("menuitem", { name: "Add to Watchlist" });
  await waitFor(() => expect(add).not.toHaveAttribute("aria-disabled"));
});
