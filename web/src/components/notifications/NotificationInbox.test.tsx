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

const notices = [
  {
    id: "notice-webhook",
    type: "webhook.auto_disabled",
    profile_id: "owner",
    reason_flags: {},
    created_at: new Date().toISOString(),
    read_at: null,
  },
  {
    id: "notice-destination",
    type: "plugin_destination.auto_disabled",
    profile_id: "owner",
    reason_flags: {},
    created_at: new Date(Date.now() - 60_000).toISOString(),
    read_at: null,
  },
] as unknown as AppNotification[];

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

it("shows a stopped webhook or destination with a link to notification settings", () => {
  showInbox(notices);
  for (const title of ["A webhook stopped working", "A notification destination stopped working"]) {
    const link = screen.getByText(title).closest("a");
    expect(link?.getAttribute("href")).toBe("/settings/notifications");
    expect(within(link!).getByText("Open notification settings to fix it.")).toBeTruthy();
  }
});

it("shows a request plugin's own words, and opens the title they are about", async () => {
  const row = {
    ...notices[0],
    type: "request.update",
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

it("toasts a stopped webhook or destination as the inbox titles it", () => {
  expect(notificationToast(notices[0]!)?.title).toBe("A webhook stopped working");
  expect(notificationToast(notices[1]!)?.title).toBe("A notification destination stopped working");
});

it("names the title of a problem notice only when the reporter can still open it", () => {
  const issueNotices = [
    {
      id: "notice-issue-titled",
      type: "issue.resolved",
      profile_id: "owner",
      // The delivery joins the episode, but the row opens the report.
      episode_id: "ep1",
      series_id: "show1",
      reason_flags: {
        report_id: "r1",
        title: "Severance",
        season_number: 1,
        episode_number: 3,
        note: "Replaced the file",
      },
      created_at: new Date().toISOString(),
      read_at: null,
    },
    {
      id: "notice-issue-untitled",
      type: "issue.reply",
      profile_id: "owner",
      reason_flags: { report_id: "r2" },
      created_at: new Date(Date.now() - 60_000).toISOString(),
      read_at: null,
    },
  ] as unknown as AppNotification[];
  showInbox(issueNotices);

  const titled = screen.getByText("Severance · S01E03").closest("a");
  expect(titled?.getAttribute("href")).toBe("/issues/r1");
  expect(within(titled!).getByText("Resolved: Replaced the file")).toBeTruthy();

  const untitled = screen.getByText("An issue you reported").closest("a");
  expect(untitled?.getAttribute("href")).toBe("/issues/r2");
  expect(within(untitled!).getByText("An admin replied to your issue")).toBeTruthy();
  expect(notificationToast(issueNotices[1]!)?.title).toBe("An issue you reported");
});
