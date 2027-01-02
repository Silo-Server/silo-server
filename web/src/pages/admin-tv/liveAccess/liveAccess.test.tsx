import "@/pages/admin-tv/access/adminTvAccess.test-support";

import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, useNavigate } from "react-router";
import { expect, it, vi } from "vitest";

import {
  sendReviewed,
  setLiveAccessReviewer,
  type LiveAccessReview,
} from "@/api/v2/liveAccessReview";
import { v2, V2ProblemError } from "@/api/v2/request";
import { serve } from "@/pages/admin-tv/access/adminTvAccess.test-support";
import { reply as answer } from "@/pages/admin-tv/adminTv.test-support";

import { LiveAccessCard } from "./LiveAccessCard";
import { LiveAccessReviewHost } from "./LiveAccessReviewHost";
import { EditProfileChannels } from "./ProfileLiveLine";

const reply = (options: unknown, body: unknown) => answer(options, body, { ETag: '"1"' });
const none = { count: 0, channel_ids: [] };
const person = (change: object) => ({
  user_id: "7",
  user_name: "parent",
  profile_id: "p",
  profile_name: "Teen",
  before: 1,
  after: 2,
  added: none,
  removed: none,
  added_later: none,
  removed_later: none,
  unrated_opened: none,
  unrated_closed: none,
  unrated_granted: none,
  unrated_ungranted: none,
  waiting: none,
  stays: [],
  stay_count: 0,
  ...change,
});
const review = (token: string, profiles: object[]) =>
  ({
    token,
    changes_access: true,
    profiles,
    profile_count: profiles.length,
    allowed: [],
    channels: [
      { id: "h1", name: "Sports One", number: "1", source_id: "s1" },
      { id: "h2", name: "Toons", number: "2", source_id: "s1" },
    ],
  }) as unknown as LiveAccessReview;
const refuse = (live_access_review: LiveAccessReview) => {
  throw new V2ProblemError("save", {
    type: "https://siloserver.org/docs/api/v2/problems/live_access_review_required",
    title: "Live access review required",
    status: 409,
    detail: "Review the change.",
    instance: "urn:silo:request:1",
    live_access_review,
  } as never);
};
const draft = (answer: object = {}) => ({
  channels: 3,
  virtual_channels: 6,
  automatic: none,
  single: none,
  channel_details: [],
  collections: [
    {
      collection_id: "c1",
      name: "Cartoons",
      channels: 7,
      ready: 4,
      adds: 4,
      off: 0,
      not_in_account: 0,
      above_limit: 2,
      waiting: 1,
    },
  ],
  ...answer,
});

function show(ui: React.ReactElement) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>{ui}</MemoryRouter>
    </QueryClientProvider>,
  );
  return client;
}

const headersOf = (key: string) =>
  vi
    .mocked(v2)
    .mock.calls.filter(([op]) => op === key)
    .map(
      ([, options]) =>
        (options as { headers?: Record<string, string> }).headers?.["Silo-Live-Access-Review"],
    );

it("saves a user's own setting only as it was reviewed, and reviews again when that changed", async () => {
  const put = "PUT /api/v2/admin/tv/live-access/users/{user_id}";
  const setting = (mode: string, targets: object[] = []) => ({
    subject: { kind: "user", user_id: "7", name: "parent" },
    mode,
    targets,
    channels: 3,
  });
  serve({
    "GET /api/v2/admin/tv/live-access/users/{user_id}": (o) =>
      reply(o, {
        ...setting("group"),
        group: {
          group_id: "3",
          name: "Relatives",
          mode: "chosen",
          targets: [{ kind: "source", source_id: "s1", name: "Rooftop antenna", channels: 3 }],
        },
      }),
    "POST /api/v2/admin/tv/live-access/draft": () => draft(),
    [put]: (options) => {
      const token = (options as { headers: Record<string, string> }).headers[
        "Silo-Live-Access-Review"
      ];
      if (token === "preview")
        refuse(review("first", [person({ added: { count: 1, channel_ids: ["h1"] } })]));
      if (token === "first")
        refuse(review("second", [person({ added: { count: 2, channel_ids: ["h1", "h2"] } })]));
      return reply(options, setting("chosen"));
    },
  });
  show(<LiveAccessCard subject={{ kind: "user", userId: "7" }} name="parent" />);
  fireEvent.click(await screen.findByRole("button", { name: "Edit channels for parent" }));
  const dialog = await screen.findByRole("dialog");
  // It starts as a copy of what the group gives.
  fireEvent.click(within(dialog).getByRole("radio", { name: "Choose what to include" }));
  expect(await within(dialog).findByRole("checkbox", { name: "Rooftop antenna" })).toHaveAttribute(
    "data-state",
    "checked",
  );
  fireEvent.click(await within(dialog).findByRole("checkbox", { name: "Cartoons" }));
  fireEvent.click(within(dialog).getByRole("button", { name: "Review changes" }));

  expect(await within(dialog).findByText("1 channel added")).toBeInTheDocument();
  expect(
    within(dialog).getByText("parent will get their own setting and stop following Relatives."),
  ).toBeInTheDocument();
  fireEvent.click(within(dialog).getByRole("button", { name: "Save changes" }));
  expect(await within(dialog).findByText("2 channels added")).toBeInTheDocument();
  expect(within(dialog).getByText(/Something changed while you were reading/)).toBeInTheDocument();
  fireEvent.click(within(dialog).getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(headersOf(put)).toEqual(["preview", "first", "second"]);
});

it("says what a collection gives a limited profile, and opens unrated programs only when asked", async () => {
  const path = "/api/v2/admin/tv/live-access/users/{user_id}/profiles/{profile_id}";
  const bodies: unknown[] = [];
  serve({
    [`GET ${path}`]: (o) =>
      reply(o, {
        subject: {
          kind: "profile",
          user_id: "7",
          profile_id: "p",
          name: "Teen",
          user_name: "parent",
        },
        mode: "chosen",
        targets: [
          {
            kind: "channel",
            channel_id: "h1",
            name: "Sports One",
            channels: 1,
            unrated_blocked: true,
          },
        ],
        channels: 1,
      }),
    "POST /api/v2/admin/tv/live-access/draft": () => draft({ content_rating: "PG" }),
    [`PUT ${path}`]: (options) => {
      bodies.push((options as { body: unknown }).body);
      refuse(review("r", [person({ unrated_opened: { count: 1, channel_ids: ["h1"] } })]));
    },
  });
  show(<EditProfileChannels profileId="p" name="Teen" user={{ id: "7", name: "parent" }} />);
  fireEvent.click(screen.getByRole("button", { name: "Edit channels for Teen" }));
  expect(await screen.findByText("Adds 4 of 7 · 1 waiting · 2 above PG")).toBeInTheDocument();
  const dialog = screen.getByRole("dialog");
  expect(within(dialog).queryByText("Sources")).toBeNull();
  fireEvent.click(within(dialog).getByRole("checkbox", { name: "Cartoons" }));
  fireEvent.click(within(dialog).getByRole("button", { name: "Review changes" }));
  const open = await within(dialog).findByRole("checkbox", {
    name: "Also allow programs without a rating",
  });
  expect(open).toHaveAttribute("data-state", "unchecked");
  fireEvent.click(open);
  await waitFor(() => expect(bodies).toHaveLength(2));
  expect(bodies[0]).not.toHaveProperty("open_unrated");
  expect(bodies[1]).toHaveProperty("open_unrated", true);
});

it.each([
  ["virtual channels only", [{ kind: "virtual" }], true],
  [
    "a tuner too",
    [{ kind: "virtual" }, { kind: "source", source_id: "s1", name: "Antenna" }],
    false,
  ],
])("says that a group with %s starts without live sources", async (_, targets, noted) => {
  serve({
    "GET /api/v2/admin/tv/live-access/groups/{group_id}": (o) =>
      reply(o, {
        subject: { kind: "group", group_id: "3", name: "Relatives" },
        mode: "chosen",
        targets,
        channels: 2,
      }),
  });
  show(<LiveAccessCard subject={{ kind: "group", groupId: "3" }} name="Relatives" />);
  expect(await screen.findByText(/^All virtual channels.* 2 channels$/)).toBeVisible();
  expect(screen.queryAllByText(/New access groups start with virtual channels only/)).toHaveLength(
    noted ? 1 : 0,
  );
});

it("puts a collection's channels in its place, one by one", async () => {
  const drafts: { expand?: object; targets: { kind: string }[] }[] = [];
  serve({
    "GET /api/v2/admin/tv/live-access/groups/{group_id}": (o) =>
      reply(o, {
        subject: { kind: "group", group_id: "3", name: "Relatives" },
        mode: "chosen",
        targets: [{ kind: "collection", collection_id: "c1", name: "Cartoons", channels: 2 }],
        channels: 2,
      }),
    "GET /api/v2/admin/tv/channels": () =>
      Promise.resolve({
        items: [{ id: "h2", name: "Toons", mode: "live", enabled: true, collection_ids: ["c1"] }],
        page: { has_more: false },
        counts: { matching: 1 },
      }),
    "POST /api/v2/admin/tv/live-access/draft": (options) => {
      const { body } = options as { body: (typeof drafts)[number] };
      drafts.push(body);
      return draft(
        body.expand && {
          single: { count: 2, channel_ids: ["h1", "h2"] },
          channel_details: [
            { id: "h1", name: "Sports One" },
            { id: "h2", name: "Toons" },
          ],
        },
      );
    },
  });
  show(<LiveAccessCard subject={{ kind: "group", groupId: "3" }} name="Relatives" />);
  fireEvent.click(await screen.findByRole("button", { name: "Edit channels for Relatives" }));
  const dialog = await screen.findByRole("dialog");
  fireEvent.change(within(dialog).getByRole("searchbox", { name: "Find a channel" }), {
    target: { value: "toons" },
  });
  expect(await within(dialog).findByText("Included through Cartoons")).toBeInTheDocument();
  fireEvent.click(within(dialog).getByRole("button", { name: "Add its channels one by one" }));
  expect(await within(dialog).findByText(/Relatives stops following Cartoons/)).toBeInTheDocument();
  expect(within(dialog).getByRole("checkbox", { name: "Cartoons" })).toHaveAttribute(
    "data-state",
    "unchecked",
  );
  await waitFor(() =>
    expect(drafts.at(-1)?.targets.map((target) => target.kind)).toEqual(["channel", "channel"]),
  );
});

it("repeats any other save with the token of the review that was approved, and not without", async () => {
  const sent: (string | undefined)[] = [];
  const send = (token: string | undefined) => {
    sent.push(token);
    return token === "ok" ? Promise.resolve("saved") : Promise.reject(new Error("refused"));
  };
  const asked = review("ok", []);
  await expect(sendReviewed(send, () => asked)).rejects.toThrow("refused");
  let approve = true;
  const stop = setLiveAccessReviewer(
    () => Promise.resolve(approve),
    () => "This change was not saved.",
  );
  await expect(sendReviewed(send, () => asked)).resolves.toBe("saved");
  approve = false;
  await expect(sendReviewed(send, () => asked)).rejects.toThrow("This change was not saved.");
  stop();
  expect(sent).toEqual([undefined, undefined, "ok", undefined]);
});

it("saves against what was read when the draft began, and keeps what is ticked while channels are split", async () => {
  const path = "/api/v2/admin/tv/live-access/groups/{group_id}";
  const matches: unknown[] = [];
  let version = 1;
  let split = (_: unknown) => {};
  serve({
    [`GET ${path}`]: (o) =>
      answer(
        o,
        {
          subject: { kind: "group", group_id: "3", name: "Relatives" },
          mode: "chosen",
          targets: [{ kind: "collection", collection_id: "c1", name: "Cartoons", channels: 2 }],
          channels: version,
        },
        { ETag: `"${version}"` },
      ),
    "GET /api/v2/admin/tv/channels": () =>
      Promise.resolve({
        items: [{ id: "h2", name: "Toons", mode: "live", enabled: true, collection_ids: ["c1"] }],
        page: { has_more: false },
        counts: { matching: 1 },
      }),
    "POST /api/v2/admin/tv/live-access/draft": (options) =>
      (options as { body: { expand?: object } }).body.expand
        ? new Promise((resolve) => (split = resolve))
        : draft(),
    [`PUT ${path}`]: (options) => {
      const sent = options as {
        headers: Record<string, string>;
        body: { targets: { kind: string }[] };
      };
      matches.push(
        sent.headers["If-Match"],
        sent.body.targets.map((target) => target.kind),
      );
      refuse(review("r", [person({ unrated_granted: { count: 1, channel_ids: ["h1"] } })]));
    },
  });
  const client = show(
    <LiveAccessCard subject={{ kind: "group", groupId: "3" }} name="Relatives" />,
  );
  fireEvent.click(await screen.findByRole("button", { name: "Edit channels for Relatives" }));
  const dialog = await screen.findByRole("dialog");
  fireEvent.change(within(dialog).getByRole("searchbox", { name: "Find a channel" }), {
    target: { value: "toons" },
  });
  fireEvent.click(
    await within(dialog).findByRole("button", { name: "Add its channels one by one" }),
  );
  fireEvent.click(within(dialog).getByRole("checkbox", { name: "All virtual channels" }));
  split(
    draft({
      single: { count: 1, channel_ids: ["h2"] },
      channel_details: [{ id: "h2", name: "Toons" }],
    }),
  );
  await within(dialog).findByText(/Relatives stops following Cartoons/);

  version = 2;
  void client.refetchQueries({ type: "active" });
  await screen.findByText("Cartoons · 2 channels");
  fireEvent.click(within(dialog).getByRole("button", { name: "Review changes" }));
  // What is reviewed is what will be saved: nothing is ticked meanwhile.
  expect(within(dialog).getByRole("checkbox", { name: "All virtual channels" })).toBeDisabled();
  // A grant that changes nothing today is still said.
  expect(await within(dialog).findByText(/can keep playing.*Sports One/)).toBeInTheDocument();
  expect(matches).toEqual(['"1"', ["virtual", "channel"]]);
});

it("gives up a save whose review is open when the page is left", async () => {
  function Leave() {
    const navigate = useNavigate();
    return <button onClick={() => void navigate("/elsewhere")}>Leave</button>;
  }
  show(
    <>
      <Leave />
      <LiveAccessReviewHost />
    </>,
  );
  const sent: unknown[] = [];
  const saving = sendReviewed(
    (token) => {
      sent.push(token);
      return Promise.reject(new Error("refused"));
    },
    () => review("ok", []),
  );
  const refused = expect(saving).rejects.toThrow("This change was not saved.");
  await screen.findByRole("dialog");
  fireEvent.click(screen.getByText("Leave"));
  await refused;
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(sent).toEqual([undefined]);
});

it("gives up a save whose review comes after its page was left", async () => {
  function Leave() {
    const navigate = useNavigate();
    return <button onClick={() => void navigate("/elsewhere")}>Leave</button>;
  }
  show(
    <>
      <Leave />
      <LiveAccessReviewHost />
    </>,
  );
  let refuseNow = () => {};
  const saving = sendReviewed(
    () => new Promise((_, reject) => (refuseNow = () => reject(new Error("refused")))),
    () => review("ok", []),
  );
  const refused = expect(saving).rejects.toThrow("This change was not saved.");
  fireEvent.click(screen.getByText("Leave"));
  refuseNow();
  await refused;
  expect(screen.queryByRole("dialog")).toBeNull();
});
