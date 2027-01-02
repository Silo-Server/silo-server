import "@/pages/admin-tv/access/adminTvAccess.test-support";

import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { expect, it } from "vitest";

import type { AdminTvCollection } from "@/api/v2/adminTv";
import { V2ProblemError } from "@/api/v2/request";
import { serve } from "@/pages/admin-tv/access/adminTvAccess.test-support";
import { reply } from "@/pages/admin-tv/adminTv.test-support";

import { CollectionAccessDialog } from "./CollectionAccessDialog";

const collection = (id: string, name: string) => ({ id, name }) as AdminTvCollection;
const antenna = { kind: "source", source_id: "s1", name: "Rooftop antenna", channels: 3 };
const game = { kind: "collection", collection_id: "c1", name: "Match night", channels: 2 };
const row = (kind: string, name: string, more: object) => ({
  kind,
  name,
  mode: "chosen",
  channels: 0,
  via: [],
  used_by: [],
  used_by_count: 0,
  not_in_account: 0,
  above_limit: 0,
  waiting: 0,
  ...more,
});

/** Group Relatives has the antenna and Match night, and guest follows it. */
function open(add: boolean, collections: AdminTvCollection[]) {
  const saved: { to: string; targets: string[] }[] = [];
  const setting = (kind: string, mode: string, targets: object[], group?: object) => (o: unknown) =>
    reply(o, { subject: { kind, name: kind }, mode, targets, channels: 5, group }, { ETag: '"1"' });
  const put = (to: string) => (options: unknown) => {
    const { headers, body } = options as {
      headers: Record<string, string>;
      body: { targets: { source_id?: string; collection_id?: string }[] };
    };
    // The server refuses a target with what only a read says of it.
    expect(body.targets.filter((target) => "channels" in target)).toEqual([]);
    if (headers["Silo-Live-Access-Review"] === "preview")
      throw new V2ProblemError("save", {
        type: "https://siloserver.org/docs/api/v2/problems/live_access_review_required",
        title: "Live access review required",
        status: 409,
        detail: "Review the change.",
        instance: "urn:silo:request:1",
        live_access_review: {
          token: "ok",
          changes_access: true,
          profiles: [],
          profile_count: 0,
          allowed: [],
          channels: [],
        },
      } as never);
    saved.push({ to, targets: body.targets.map((t) => t.source_id ?? t.collection_id ?? "") });
    return setting(to, "chosen", [])(options);
  };
  serve({
    "GET /api/v2/admin/tv/live-access/subjects": () => ({
      channels: 0,
      has: 0,
      none: 0,
      waiting: { count: 0, channel_ids: [] },
      channel_details: [],
      items: [
        row("group", "Relatives", { group_id: "3", used_by: ["guest"], used_by_count: 1 }),
        row("user", "guest", { user_id: "7", mode: "group", group_id: "4", group_name: "Before" }),
      ],
      page: { has_more: false },
    }),
    "GET /api/v2/admin/tv/live-access/groups/{group_id}": setting("group", "chosen", [
      antenna,
      game,
    ]),
    // The group comes with the user, whatever the list said before.
    "GET /api/v2/admin/tv/live-access/users/{user_id}": setting("user", "group", [], {
      group_id: "3",
      name: "Relatives",
      mode: "chosen",
      targets: [antenna, game],
    }),
    "PUT /api/v2/admin/tv/live-access/groups/{group_id}": put("group"),
    "PUT /api/v2/admin/tv/live-access/users/{user_id}": put("user"),
  });
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <CollectionAccessDialog
          collections={collections}
          add={add}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return saved;
}

async function approve() {
  const review = screen.getByRole("button", { name: "Review changes" });
  await waitFor(() => expect(review).toBeEnabled());
  fireEvent.click(review);
  // Nobody else is picked while the review of this one is worked out.
  for (const instead of screen.queryAllByRole("button", { name: /instead$/ }))
    expect(instead).toBeDisabled();
  fireEvent.click(await screen.findByRole("button", { name: "Save changes" }));
}

it("adds a collection to what a user has from its group, and says that the user leaves it", async () => {
  const saved = open(true, [collection("c1", "Match night"), collection("c2", "Cartoon time")]);
  fireEvent.click(await screen.findByRole("radio", { name: /^guest/ }));
  expect(
    await screen.findByText("guest will get their own setting and stop following Relatives."),
  ).toBeInTheDocument();
  expect(screen.getByText("Unchanged: Match night")).toBeInTheDocument();
  await approve();
  await waitFor(() => expect(saved).toEqual([{ to: "user", targets: ["s1", "c1", "c2"] }]));
});

it("removes a collection for the group instead of for a user who follows it, and keeps the rest", async () => {
  const saved = open(false, [collection("c1", "Match night")]);
  fireEvent.click(await screen.findByRole("radio", { name: /^guest/ }));
  expect(await screen.findByText("guest has access through Relatives.")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Review changes" })).toBeDisabled();
  fireEvent.click(screen.getByRole("button", { name: "Remove access for Relatives instead" }));
  expect(
    within(screen.getByRole("group", { name: "Who" })).getByRole("radio", { name: /^Relatives/ }),
  ).toBeChecked();
  await approve();
  await waitFor(() => expect(saved).toEqual([{ to: "group", targets: ["s1"] }]));
});
