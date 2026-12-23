import { afterEach, expect, it, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { setAccessToken, setProfileId } from "@/api/client";
import type { AppNotification } from "@/api/types";
import { listNotifications } from "@/api/v2/notifications";
import { notificationToast } from "@/hooks/queries/notifications";
import { NotificationInbox } from "./NotificationInbox";

vi.mock("@/hooks/queries/notifications", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/notifications")>()),
  useMarkNotificationsRead: () => ({ mutate: vi.fn(), isPending: false }),
  useSetManyNotificationSeriesMuted: () => ({ mutate: vi.fn(), isPending: false }),
}));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function showInbox(notifications: AppNotification[]) {
  const list = {
    isLoading: false,
    isError: false,
    hasNextPage: false,
    data: { pages: [{ notifications }] },
  } as unknown as Parameters<typeof NotificationInbox>[0]["list"];
  render(
    <MemoryRouter>
      <NotificationInbox
        switcher={null}
        status="all"
        onStatusChange={() => {}}
        list={list}
        unreadCount={notifications.length}
        markAllRead={{ mutate: vi.fn(), isPending: false } as never}
        canMuteSeries={false}
      />
    </MemoryRouter>,
  );
}

it("shows a request plugin's own words, and opens the title they are about", async () => {
  const row = {
    id: "notice-request",
    type: "request.update",
    profile_id: "owner",
    created_at: new Date().toISOString(),
    read_at: null,
    reason_flags: {
      media_type: "movie",
      tmdb_id: 603,
      title: "The Matrix",
      message: "Sam asks for this.",
    },
  };
  vi.stubGlobal("fetch", async () => {
    const page = { items: [row], page: { has_more: false }, read_cutoff: "cutoff" };
    return new Response(JSON.stringify(page), { headers: { "Content-Type": "application/json" } });
  });
  setAccessToken("account");
  setProfileId("owner");
  const { notifications } = await listNotifications("all");

  showInbox(notifications);
  const link = screen.getByText("The Matrix").closest("a");
  expect(link?.getAttribute("href")).toBe("/title/movie/603");
  expect(within(link!).getByText("Sam asks for this.")).toBeTruthy();
  expect(notificationToast(notifications[0]!)).toEqual({
    title: "The Matrix",
    description: "Sam asks for this.",
  });
});
