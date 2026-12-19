import { renderToStaticMarkup } from "react-dom/server";
import { MemoryRouter } from "react-router";
import { expect, it, vi } from "vitest";
import { NowPlayingWidget } from "./NowPlayingWidget";

vi.mock("@/hooks/queries/admin/stats", () => ({
  useAdminSessions: () => ({
    data: [
      {
        session_id: "session-1",
        user_id: 42,
        username: "Alex",
        profile_name: "   ",
        profile_id: "profile-2",
      },
    ],
  }),
}));

it("shows the profile ID when the name is whitespace", () => {
  const html = renderToStaticMarkup(
    <MemoryRouter>
      <NowPlayingWidget />
    </MemoryRouter>,
  );

  expect(html).toContain(">profile-2</span>");
});
