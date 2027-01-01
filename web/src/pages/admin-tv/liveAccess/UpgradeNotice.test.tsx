// @vitest-environment jsdom
import { sentAll, serve } from "@/pages/admin-tv/access/adminTvAccess.test-support";

import { fireEvent, screen, waitFor } from "@testing-library/react";
import { expect, it } from "vitest";

import { renderTvPage, reply } from "@/pages/admin-tv/adminTv.test-support";

import { UpgradeNotice } from "./UpgradeNotice";

const channels = (count: number) =>
  Array.from({ length: count }, (_, i) => ({ id: String(i), name: `Channel ${i + 1}` }));

it("says what the update took from whom and why, until it is dismissed for good", async () => {
  const dismiss = "POST /api/v2/admin/tv/live-access/upgrade/dismiss";
  const change = {
    removed: [],
    removed_count: 0,
    automatic: [],
    automatic_count: 0,
    restorable: false,
  };
  serve({
    "GET /api/v2/admin/tv/live-access/upgrade": (options) =>
      reply(options, {
        upgrade: {
          at: "2027-01-01T00:00:00.000Z",
          collections: [{ id: "c9", name: "Teen's channels" }],
          no_live_streams_count: 2,
          profile_count: 3,
          profiles: [
            {
              ...change,
              user_id: "7",
              user_name: "guest",
              profile_id: "p1",
              profile_name: "Junior",
              removed: channels(50),
              removed_count: 60,
              restorable: true,
            },
            {
              ...change,
              user_id: "8",
              user_name: "parent",
              profile_id: "p2",
              profile_name: "Kid",
              removed: channels(1),
              removed_count: 1,
              automatic: channels(2),
              automatic_count: 2,
              content_rating: "PG",
            },
          ],
        },
      }),
    [dismiss]: (options) => reply(options, undefined),
  });
  renderTvPage(<UpgradeNotice />);
  expect(await screen.findByText("60 channels removed")).toBeVisible();
  expect(screen.getByText(/Channel 5.? and 55 more$/)).toBeVisible();
  // Access is given back where it is set: on the user.
  expect(screen.getByRole("link", { name: "guest" })).toHaveAttribute(
    "href",
    "/admin/users/7?tab=access",
  );
  // A kids profile's limit is why: giving its user access would not help.
  expect(screen.getByText(/is now limited to PG on Live/)).toBeVisible();
  expect(screen.queryByRole("link", { name: "parent" })).toBeNull();
  expect(screen.getByText(/2 virtual channels added/)).toBeVisible();
  expect(screen.getByText(/2 users have a live stream limit of 0/)).toBeVisible();
  expect(screen.getByText("1 more profile")).toBeVisible();
  expect(screen.getByRole("link", { name: "Teen's channels" })).toHaveAttribute(
    "href",
    "/admin/live/collections/c9",
  );

  fireEvent.click(screen.getByRole("button", { name: "Got it" }));
  await waitFor(() => expect(screen.queryByText("Changed by the update")).toBeNull());
  expect(sentAll(dismiss)).toHaveLength(1);
});
