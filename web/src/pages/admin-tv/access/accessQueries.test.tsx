// @vitest-environment jsdom
import { page, GROUP_ACCESS, serve, sentAll, pick, allowances } from "./adminTvAccess.test-support";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";

import AdminTvCollections from "../AdminTvCollections";
import { renderTvPage, reply, tvCollection } from "../adminTv.test-support";
import { AccessExplain } from "./AccessExplain";
import { SourcePicker } from "./accessPickers";
import { SubjectCard } from "./SubjectCard";
import { TvAllowancesCard } from "./TvAllowancesCard";
import { TvWhoCanWatch } from "./TvWhoCanWatch";

// --- Pickers ------------------------------------------------------------------

it("cannot pick a cached source with Enter after a failed refresh hides its option", async () => {
  const client = new QueryClient();
  const select = vi.fn();
  let reads = 0;
  serve({
    "GET /api/v2/admin/tv/sources": (options) =>
      reads++ === 0
        ? reply(options, page([{ id: "1", name: "Antenna", kind: "tuner" }]))
        : Promise.reject(v2Problem(503, "dependency_unavailable", "Try later.")),
  });
  render(
    <QueryClientProvider client={client}>
      <SourcePicker value={null} onChange={select} />
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole("combobox", { name: "Source" }));
  const option = await screen.findByRole("option", { name: "Antenna" });
  const input = screen.getByRole("combobox", { name: "Search Source" });
  fireEvent.keyDown(input, { key: "ArrowDown" });
  expect(input).toHaveAttribute("aria-activedescendant", option.id);
  await act(() => client.invalidateQueries());
  await screen.findByRole("alert");
  fireEvent.keyDown(input, { key: "Enter" });
  expect(select).not.toHaveBeenCalled();
  expect(input).not.toHaveAttribute("aria-activedescendant");
});

it("reads a source's groups a page at a time and searches them on the server", async () => {
  const groups = "GET /api/v2/admin/tv/sources/{source_id}/groups";
  serve({
    [GROUP_ACCESS]: (options) => reply(options, allowances("restricted", []), { ETag: '"a1"' }),
    [groups]: (options) => {
      const query = (options as { query: { cursor?: string; q?: string } }).query;
      if (query.q)
        return reply(
          options,
          page([{ name: "Weather", channel_count: 2, present_count: 2, enabled_count: 2 }]),
        );
      return query.cursor
        ? reply(
            options,
            page([{ name: "Sports", channel_count: 3, present_count: 3, enabled_count: 3 }]),
          )
        : reply(
            options,
            page([{ name: "News", channel_count: 5, present_count: 5, enabled_count: 5 }], "next"),
          );
    },
  });
  renderTvPage(
    <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />,
  );
  fireEvent.click(await screen.findByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "Source group" }));
  await pick("Source", "Rooftop antenna");
  fireEvent.click(await screen.findByRole("combobox", { name: "Group" }));
  expect(await screen.findByRole("option", { name: "News" })).toBeVisible();
  expect(sentAll(groups)[0]).toMatchObject({ path: { source_id: "s1" }, query: { limit: 50 } });
  fireEvent.click(screen.getByRole("button", { name: "Show more" }));
  expect(await screen.findByRole("option", { name: "Sports" })).toBeVisible();
  expect(sentAll(groups)[1]).toMatchObject({ query: { cursor: "next" } });
  fireEvent.change(screen.getByRole("combobox", { name: "Search Group" }), {
    target: { value: "weat" },
  });
  fireEvent.click(await screen.findByRole("option", { name: "Weather" }));
  expect(sentAll(groups).some((call) => call.query?.q === "weat")).toBe(true);
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  expect(screen.getByText("Weather in Rooftop antenna")).toBeVisible();
});

it("pages a picker's next page error and lets it be tried again", async () => {
  const groups = "GET /api/v2/admin/tv/sources/{source_id}/groups";
  let more = 0;
  serve({
    [GROUP_ACCESS]: (options) => reply(options, allowances("restricted", []), { ETag: '"a1"' }),
    [groups]: (options) => {
      const query = (options as { query: { cursor?: string } }).query;
      if (!query.cursor)
        return reply(
          options,
          page([{ name: "News", channel_count: 5, present_count: 5, enabled_count: 5 }], "next"),
        );
      return more++ === 0
        ? Promise.reject(v2Problem(503, "dependency_unavailable", "Try later."))
        : reply(
            options,
            page([{ name: "Sports", channel_count: 3, present_count: 3, enabled_count: 3 }]),
          );
    },
  });
  renderTvPage(
    <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />,
  );
  fireEvent.click(await screen.findByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "Source group" }));
  await pick("Source", "Rooftop antenna");
  fireEvent.click(await screen.findByRole("combobox", { name: "Group" }));
  fireEvent.click(await screen.findByRole("button", { name: "Show more" }));
  expect(await screen.findByText("Could not load more.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("option", { name: "Sports" })).toBeVisible();
});

// --- Who can watch ------------------------------------------------------------

it("lists who can watch a source, whole or in part, pages it, and says everyone may while access is open", async () => {
  serve({
    "GET /api/v2/admin/tv/access/reach": (options) => {
      const cursor = (options as { query: { cursor?: string } }).query.cursor;
      return reply(options, {
        mode: "everyone",
        target: { kind: "source", source_id: "s1" },
        channels: 40,
        items: cursor
          ? [
              {
                subject: { kind: "user", user_id: "2", name: "sam" },
                via: [{ kind: "all" }],
                whole: true,
              },
            ]
          : [
              {
                subject: { kind: "group", group_id: "3", name: "Family" },
                via: [{ kind: "source", source_id: "s1" }],
                whole: true,
              },
              {
                subject: {
                  kind: "profile",
                  user_id: "7",
                  profile_id: "p",
                  name: "Robin",
                  user_name: "sam",
                  child: true,
                },
                via: [{ kind: "source_group", source_id: "s1", group: "Kids" }],
                whole: false,
              },
            ],
        page: cursor ? { has_more: false } : { has_more: true, next_cursor: "more" },
      });
    },
  });
  renderTvPage(<TvWhoCanWatch target={{ sourceId: "s1" }} />);
  expect(await screen.findByText("Group: Family")).toBeVisible();
  expect(screen.getByText("Robin (sam, child)")).toBeVisible();
  expect(screen.getByText("Partial")).toBeVisible();
  expect(await screen.findByText("Kids in Rooftop antenna")).toBeVisible();
  expect(screen.getByText(/Live is open to everyone/)).toBeVisible();
  expect(screen.getByText("40 enabled channels")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Show more" }));
  expect(await screen.findByText("Account: sam")).toBeVisible();
});

it("shows an empty source without claiming any allowance covers channels", async () => {
  serve({
    "GET /api/v2/admin/tv/access/reach": (options) =>
      reply(options, {
        mode: "restricted",
        channels: 0,
        target: { kind: "source", source_id: "s1" },
        items: [
          {
            subject: { kind: "user", user_id: "2", name: "sam" },
            via: [{ kind: "all" }],
            whole: false,
          },
        ],
        page: { has_more: false },
      }),
  });
  renderTvPage(<TvWhoCanWatch target={{ sourceId: "s1" }} />);
  expect(await screen.findByText("Account: sam")).toBeVisible();
  expect(screen.queryByText(/Full|Partial/)).toBeNull();
  expect(screen.getByText(/No enabled channels/)).toBeVisible();
  expect(sentAll("GET /api/v2/admin/tv/collections")).toHaveLength(0);
  expect(sentAll("GET /api/v2/admin/tv/sources")).toHaveLength(0);
});

// --- Explain ------------------------------------------------------------------

it("explains a channel rule by rule, in the server's order, with what passed each", async () => {
  serve({
    "GET /api/v2/admin/tv/channels": (options) =>
      reply(options, {
        items: [{ id: "ch-1", name: "Toons", number: "4" }],
        page: { has_more: false },
        counts: {},
      }),
    "GET /api/v2/admin/tv/access/explain": (options) =>
      reply(options, {
        mode: "restricted",
        user: { id: "2", name: "sam", administrator: false },
        profile: { id: "p1", name: "Robin", child: true },
        allowances: [
          {
            subject: { kind: "profile", user_id: "2", profile_id: "p1" },
            target: { kind: "collection", collection_id: "c1" },
          },
        ],
        allowed: true,
        channels: 6,
        channel: {
          id: "ch-1",
          name: "Toons",
          number: "4",
          source_id: "s1",
          visible: false,
          rules: [
            { rule: "profile", result: "pass" },
            { rule: "channel_state", result: "pass", reason: "enabled" },
            {
              rule: "access_mode",
              result: "pass",
              reason: "allowance",
              via: [
                {
                  subject: { kind: "profile", user_id: "2", profile_id: "p1" },
                  target: { kind: "collection", collection_id: "c1" },
                },
              ],
            },
            { rule: "child", result: "pass", reason: "granted" },
            { rule: "rating", result: "deny", reason: "above_ceiling" },
          ],
        },
      }),
  });
  renderTvPage(<AccessExplain userId="2" profileId="p1" />);
  await pick("Channel", /Toons/);
  await waitFor(() =>
    expect(sentAll("GET /api/v2/admin/tv/access/explain").at(-1)).toMatchObject({
      query: { user_id: "2", profile_id: "p1", channel_id: "ch-1" },
    }),
  );
  const result = await screen.findByRole("status");
  await within(result).findAllByText("Collection: Cartoons (profile permission)");
  expect(within(result).getByText("Cannot see Toons.")).toBeVisible();
  const rules = within(result)
    .getAllByRole("listitem")
    .filter((li) => li.closest("ol"));
  expect(rules.map((li) => li.textContent)).toEqual([
    "ProfileAllowed",
    "ChannelAllowedChannel is enabled",
    "AccessAllowedAllowed by permission" + "Collection: Cartoons (profile permission)",
    "Child profileAllowedIn a granted collection",
    "RatingDeniedExceeds profile rating limit",
  ]);
  expect(within(result).queryByText(/filtered by the profile’s rating/)).toBeNull();
});

it("says when an explanation cannot be given", async () => {
  serve({
    "GET /api/v2/admin/tv/access/explain": () =>
      Promise.reject(v2Problem(404, "not_found", "Profile or channel not found.")),
  });
  renderTvPage(<AccessExplain userId="2" profileId="p1" />);
  expect(await screen.findByText("Profile or channel not found.")).toBeVisible();
});

it("drops an explanation that arrives after the question changed", async () => {
  let release: (() => void) | undefined;
  serve({
    "GET /api/v2/admin/tv/channels": (options) =>
      reply(options, {
        items: [{ id: "ch-1", name: "Toons", number: "4" }],
        page: { has_more: false },
        counts: {},
      }),
    "GET /api/v2/admin/tv/access/explain": (options) =>
      (options as { query: { channel_id?: string } }).query.channel_id
        ? Promise.reject(v2Problem(404, "not_found", "Channel no longer available."))
        : new Promise(
            (resolve) =>
              (release = () =>
                resolve(
                  reply(options, {
                    mode: "restricted",
                    user: { id: "2", name: "sam", administrator: false },
                    profile: { id: "p1", name: "Robin", child: false },
                    allowances: [],
                    allowed: false,
                    channels: 0,
                  }),
                )),
          ),
  });
  renderTvPage(<AccessExplain userId="2" profileId="p1" />);
  await waitFor(() => expect(release).toBeDefined());
  await pick("Channel", /Toons/);
  await screen.findByText("Channel no longer available.");
  await act(async () => release!());
  expect(screen.queryByRole("status")).toBeNull();
});

it("refreshes profile access and collection totals on save even with an older explanation in flight", async () => {
  const access = "/api/v2/admin/tv/access/users/{user_id}/profiles/{profile_id}";
  const subject = {
    kind: "profile",
    user_id: "2",
    profile_id: "p1",
    name: "Robin",
    user_name: "sam",
    child: true,
  };
  let saved = false;
  let release: (() => void) | undefined;
  serve({
    ["GET " + access]: (options) =>
      reply(options, { subject, mode: "restricted", allowances: [] }, { ETag: '"a1"' }),
    ["PUT " + access]: (options) => {
      saved = true;
      return reply(
        options,
        {
          subject,
          mode: "restricted",
          allowances: [
            {
              target: { kind: "collection", collection_id: "3" },
              collection_name: "Kids",
              channels: 5,
            },
          ],
        },
        { ETag: '"a2"' },
      );
    },
    "GET /api/v2/admin/tv/collections": (options) =>
      reply(
        options,
        page([tvCollection({ channel_count: 5, granted_profile_count: saved ? 1 : 0 })]),
      ),
    "GET /api/v2/admin/tv/access/explain": (options) => {
      const answer = {
        mode: "restricted",
        user: { id: "2", name: "sam", administrator: false },
        profile: { id: "p1", name: "Robin", child: true },
        allowances: [],
        allowed: saved,
        channels: saved ? 5 : 0,
      };
      return saved
        ? reply(options, answer)
        : new Promise((resolve) => {
            release = () => resolve(reply(options, answer));
          });
    },
  });
  renderTvPage(
    <>
      <SubjectCard subject={{ kind: "profile", userId: "2", profileId: "p1" }} />
      <AccessExplain userId="2" profileId="p1" />
      <AdminTvCollections />
    </>,
  );
  await screen.findByRole("link", { name: /Kids/ });
  await waitFor(() => expect(release).toBeDefined());
  await pick("Collection", "Kids");
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(saved).toBe(true));
  await act(async () => release!());
  expect(await screen.findByText(/Can access Live \(5 channels\)/)).toBeVisible();
  expect(await screen.findByText("1 profile granted")).toBeVisible();
  expect(screen.queryByText(/Cannot access Live/)).toBeNull();
});
