// @vitest-environment jsdom
import {
  SETTINGS,
  GROUP_ACCESS,
  GROUP_WRITE,
  serve,
  sentAll,
  allowances,
} from "./adminTvAccess.test-support";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import { MemoryRouter } from "react-router";
import { expect, it } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import LiveTvSettings from "@/pages/admin-settings/LiveTvSettings";

import { renderTvPage, reply } from "../adminTv.test-support";
import { SubjectCard } from "./SubjectCard";
import { TvAllowancesCard } from "./TvAllowancesCard";

it("saves each allowance added or removed at once, as the whole set, with the validator it last had", async () => {
  serve({
    [GROUP_ACCESS]: (options) =>
      reply(options, allowances("restricted", [{ kind: "source", source_id: "s1" }]), {
        ETag: '"a1"',
      }),
    [GROUP_WRITE]: (options) => {
      const { body } = options as { body: { allowances: unknown[] } };
      return reply(options, allowances("restricted", body.allowances), {
        ETag: `"a${sentAll(GROUP_WRITE).length + 1}"`,
      });
    },
  });
  renderTvPage(
    <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />,
  );
  expect(await screen.findByText("All channels in Rooftop antenna")).toBeVisible();
  expect(screen.getByText("12 channels")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Remove All channels in Rooftop antenna" }));
  await waitFor(() => expect(screen.getByRole("combobox", { name: "Allow" })).toBeEnabled());
  fireEvent.click(screen.getByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  expect(await screen.findByRole("button", { name: "Already allowed" })).toBeDisabled();
  // The count is the server's, there once it is saved; nothing is left to press.
  expect(await screen.findByText("12 channels")).toBeVisible();
  expect(screen.queryByRole("button", { name: "Save permissions" })).toBeNull();
  expect(sentAll(GROUP_WRITE)).toMatchObject([
    { path: { group_id: "3" }, body: { allowances: [] }, headers: { "If-Match": '"a1"' } },
    { body: { allowances: [{ kind: "all" }] }, headers: { "If-Match": '"a2"' } },
  ]);
});

it("lays this admin's changes over the latest set when it changed elsewhere, and saves with its validator", async () => {
  let reads = 0;
  let writes = 0;
  serve({
    // Another admin added collection c2 meanwhile.
    [GROUP_ACCESS]: (options) =>
      reads++ === 0
        ? reply(options, allowances("restricted", [{ kind: "source", source_id: "s1" }]), {
            ETag: '"a1"',
          })
        : reply(
            options,
            allowances("restricted", [
              { kind: "source", source_id: "s1" },
              { kind: "collection", collection_id: "c2" },
            ]),
            { ETag: '"a2"' },
          ),
    [GROUP_WRITE]: (options) =>
      writes++ === 0
        ? Promise.reject(v2Problem(412, "precondition_failed", "Changed."))
        : reply(
            options,
            allowances("restricted", [
              { kind: "collection", collection_id: "c2" },
              { kind: "all" },
            ]),
            { ETag: '"a3"' },
          ),
  });
  renderTvPage(
    <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />,
  );
  // This admin removes the source, which is refused: the set changed meanwhile.
  fireEvent.click(
    await screen.findByRole("button", { name: "Remove All channels in Rooftop antenna" }),
  );

  // The other admin's collection is there, this admin's removal is kept.
  expect(await screen.findByText(/Reloaded latest values for: Collection: Cartoons/)).toBeVisible();
  expect(screen.getByText(/Unsaved edits kept: /)).toBeVisible();
  expect(screen.getByRole("button", { name: "Remove Collection: Cartoons" })).toBeVisible();
  expect(
    screen.queryByRole("button", { name: "Remove All channels in Rooftop antenna" }),
  ).toBeNull();
  expect(screen.getByRole("button", { name: "Save permissions" })).toBeEnabled();
  // Adding another saves both.
  fireEvent.click(screen.getByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(sentAll(GROUP_WRITE)).toHaveLength(2));
  const sent = sentAll(GROUP_WRITE)[1] as {
    body: { allowances: { kind: string }[] };
    headers: Record<string, string>;
  };
  expect(sent.headers["If-Match"]).toBe('"a2"');
  expect(sent.body.allowances.map((a) => a.kind).sort()).toEqual(["all", "collection"]);
});

it("says so, and can try again, when the latest set cannot be read after a refused save", async () => {
  let reads = 0;
  let release: (() => void) | undefined;
  serve({
    [GROUP_ACCESS]: (options) => {
      const read = reads++;
      if (read === 1) return Promise.reject(v2Problem(503, "dependency_unavailable", "Try later."));
      const answer = () => reply(options, allowances("restricted", []), { ETag: `"a${read}"` });
      // The retry's read waits, to show the draft cannot change under it.
      return read === 2 ? new Promise((resolve) => (release = () => resolve(answer()))) : answer();
    },
    [GROUP_WRITE]: () => Promise.reject(v2Problem(412, "precondition_failed", "Changed.")),
  });
  renderTvPage(
    <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />,
  );
  fireEvent.click(await screen.findByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  const alert = await screen.findByRole("alert");
  expect(alert).toHaveTextContent("Try later.");
  expect(screen.getByRole("button", { name: "Save permissions" })).toBeDisabled();
  fireEvent.click(within(alert).getByRole("button", { name: "Try again" }));
  await waitFor(() => expect(release).toBeDefined());
  expect(screen.getByRole("button", { name: "Discard" })).toBeDisabled();
  release!();
  await waitFor(() => expect(screen.queryByText("Try later.")).toBeNull());
  expect(screen.getByRole("button", { name: "Remove All channels" })).toBeVisible();
  expect(screen.getByRole("button", { name: "Discard" })).toBeEnabled();
});

it("holds a merged set over the cap until it is trimmed", async () => {
  let reads = 0;
  const theirs = Array.from({ length: 200 }, (_, i) => ({
    kind: "source_group",
    source_id: "s1",
    group: `Group ${i}`,
  }));
  serve({
    [GROUP_ACCESS]: (options) =>
      reads++ === 0
        ? reply(options, allowances("restricted", []), { ETag: '"a1"' })
        : reply(options, allowances("restricted", theirs), { ETag: '"a2"' }),
    [GROUP_WRITE]: () => Promise.reject(v2Problem(412, "precondition_failed", "Changed.")),
  });
  renderTvPage(
    <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />,
  );
  fireEvent.click(await screen.findByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  // 200 from the other admin and this admin's one: past the cap, so Save waits.
  expect(await screen.findByText("Limit of 200 permissions reached.")).toBeVisible();
  expect(screen.getByText("Remove 1 permission to save (maximum 200).")).toBeVisible();
  expect(screen.getByRole("button", { name: "Save permissions" })).toBeDisabled();
  fireEvent.click(screen.getByRole("button", { name: "Remove All channels" }));
  expect(screen.queryByRole("button", { name: "Save permissions" })).toBeNull();
});

it("explains a failed editor read, retries it and keeps focus on the card after discarding", async () => {
  let reads = 0;
  serve({
    [GROUP_ACCESS]: (options) =>
      reads++ === 0
        ? Promise.reject(v2Problem(404, "not_found", "Access group not found."))
        : reply(options, allowances("restricted", []), { ETag: '"a1"' }),
    [GROUP_WRITE]: () => Promise.reject(v2Problem(503, "dependency_unavailable", "Try later.")),
  });
  renderTvPage(<SubjectCard subject={{ kind: "group", groupId: "3" }} />);
  expect(await screen.findByText("Access group not found.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  fireEvent.click(await screen.findByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  // The save failed: the change waits, to be saved again or let go.
  expect(await screen.findByText("Try later.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Discard" }));
  expect(document.activeElement?.tagName).toMatch(/^H[23]$/);
  expect(document.activeElement).toHaveAttribute("id");
});

/** A card whose subject a button switches, as a page that reuses one card slot would. */
function SwitchingCard() {
  const [group, setGroup] = useState("3");
  return (
    <>
      <button type="button" onClick={() => setGroup("4")}>
        Switch subject
      </button>
      <SubjectCard subject={{ kind: "group", groupId: group }} />
    </>
  );
}

it("never carries one subject's draft to another", async () => {
  serve({
    [GROUP_ACCESS]: (options) => {
      const group = (options as { path: { group_id: string } }).path.group_id;
      return reply(options, allowances("restricted", [], group), { ETag: `"g${group}"` });
    },
    [GROUP_WRITE]: (options) =>
      (options as { path: { group_id: string } }).path.group_id === "3"
        ? Promise.reject(v2Problem(503, "dependency_unavailable", "Try later."))
        : reply(options, allowances("restricted", [{ kind: "all" }], "4"), { ETag: '"g4b"' }),
  });
  renderTvPage(<SwitchingCard />);
  fireEvent.click(await screen.findByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  expect(await screen.findByRole("button", { name: "Save permissions" })).toBeVisible();

  fireEvent.click(screen.getByRole("button", { name: "Switch subject" }));
  // Group 4's card starts clean: group 3's draft is gone with its card.
  await waitFor(() =>
    expect(screen.queryByRole("button", { name: "Save permissions" })).toBeNull(),
  );
  expect(await screen.findByText("No permissions added.")).toBeVisible();
  fireEvent.click(screen.getByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(sentAll(GROUP_WRITE)).toHaveLength(2));
  expect(sentAll(GROUP_WRITE)[1]).toMatchObject({
    path: { group_id: "4" },
    headers: { "If-Match": '"g4"' },
  });
});

it("shows an allowance that reaches no channel now and lets it be removed, and names a refused one", async () => {
  serve({
    [GROUP_ACCESS]: (options) =>
      reply(
        options,
        allowances("restricted", [
          { target: { kind: "source_group", source_id: "s1", group: "Gone" }, channels: 0 },
          { target: { kind: "collection", collection_id: "c1" }, channels: 4 },
        ]),
        { ETag: '"a1"' },
      ),
    [GROUP_WRITE]: () => {
      const refused = v2Problem(422, "validation_failed", "Invalid.");
      refused.problem.errors = [
        { location: "body.allowances[0]", code: "invalid", detail: "names no collection" },
      ];
      return Promise.reject(refused);
    },
  });
  renderTvPage(
    <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />,
  );
  expect(await screen.findByText("Gone in Rooftop antenna")).toBeVisible();
  expect(screen.getByText("No enabled channels")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Remove Gone in Rooftop antenna" }));
  expect(screen.queryByText("Gone in Rooftop antenna")).toBeNull();
  expect(await screen.findByText("Collection: Cartoons: names no collection")).toBeVisible();
});

it("refreshes permissions when a group editor reopens and saves with the new validator", async () => {
  let granted = false;
  serve({
    [GROUP_ACCESS]: (options) =>
      reply(
        options,
        allowances("restricted", granted ? [{ kind: "collection", collection_id: "c1" }] : []),
        { ETag: granted ? '"g2"' : '"g1"' },
      ),
    [GROUP_WRITE]: (options) => reply(options, allowances("restricted", []), { ETag: '"g3"' }),
  });
  const client = new QueryClient();
  const editor = (
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <SubjectCard subject={{ kind: "group", groupId: "3" }} />
      </MemoryRouter>
    </QueryClientProvider>
  );
  const view = render(editor);
  await screen.findByText("No permissions added.");
  view.unmount();

  // Another administrator granted the collection before this editor reopened.
  granted = true;
  render(editor);
  fireEvent.click(await screen.findByRole("button", { name: "Remove Collection: Cartoons" }));
  await screen.findByText("No permissions added.");
  expect(sentAll(GROUP_WRITE)).toMatchObject([
    { headers: { "If-Match": '"g2"' }, body: { allowances: [] } },
  ]);
});

it("shows what an account has through its group, apart from its own, and changes only its own", async () => {
  const own = "GET /api/v2/admin/tv/access/users/{user_id}";
  const write = "PUT /api/v2/admin/tv/access/users/{user_id}";
  const account = (targets: unknown[]) => ({
    ...allowances("restricted", targets),
    subject: { kind: "user", user_id: "7", name: "sam" },
  });
  serve({
    [GROUP_ACCESS]: (options) =>
      reply(options, allowances("restricted", [{ kind: "source", source_id: "s1" }]), {
        ETag: '"g1"',
      }),
    [own]: (options) =>
      reply(options, account([{ kind: "collection", collection_id: "c1" }]), { ETag: '"u1"' }),
    [write]: (options) => reply(options, account([]), { ETag: '"u2"' }),
  });
  renderTvPage(
    <SubjectCard
      subject={{ kind: "user", userId: "7" }}
      group={{ id: "3", name: "Default Group" }}
    />,
  );
  const group = within(await screen.findByRole("region", { name: "From Default Group" }));
  expect(await group.findByText("All channels in Rooftop antenna")).toBeVisible();
  expect(group.queryByRole("button", { name: /^Remove/ })).toBeNull();
  expect(group.getByRole("link", { name: "Edit group" })).toHaveAttribute(
    "href",
    "/admin/access-groups/3",
  );
  expect(screen.getByText("Also allowed for this user")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Remove Collection: Cartoons" }));
  await waitFor(() => expect(sentAll(write)).toHaveLength(1));
  // The group's allowances are not the account's to send.
  expect(sentAll(write)[0]).toMatchObject({ body: { allowances: [] } });
  expect(sentAll(GROUP_WRITE)).toHaveLength(0);
});

it("offers a child profile collections only", async () => {
  serve({
    "GET /api/v2/admin/tv/access/users/{user_id}/profiles/{profile_id}": (options) =>
      reply(
        options,
        {
          subject: {
            kind: "profile",
            user_id: "7",
            profile_id: "p",
            name: "Robin",
            user_name: "sam",
            child: true,
          },
          mode: "restricted",
          allowances: [],
        },
        { ETag: '"a1"' },
      ),
  });
  renderTvPage(
    <TvAllowancesCard
      subject={{ kind: "profile", userId: "7", profileId: "p" }}
      description="Profile channels"
    />,
  );
  expect(await screen.findByRole("combobox", { name: "Collection" })).toBeVisible();
  expect(screen.queryByRole("combobox", { name: "Allow" })).toBeNull();
});

it("says what the everyone mode means on each kind of card", async () => {
  serve({
    [GROUP_ACCESS]: (options) => reply(options, allowances("everyone", []), { ETag: '"a1"' }),
    "GET /api/v2/admin/tv/access/users/{user_id}/profiles/{profile_id}": (options) =>
      reply(
        options,
        {
          subject: {
            kind: "profile",
            user_id: "7",
            profile_id: "p",
            name: "Robin",
            user_name: "sam",
            child: false,
          },
          mode: "everyone",
          allowances: [],
        },
        { ETag: '"p1"' },
      ),
  });
  renderTvPage(
    <>
      <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />
      <TvAllowancesCard
        subject={{ kind: "profile", userId: "7", profileId: "p" }}
        description="Profile channels"
      />
    </>,
  );
  const groupNotice = await screen.findByText(/These permissions apply when access is/);
  expect(within(groupNotice).getByRole("link", { name: "restricted" })).toHaveAttribute(
    "href",
    "/admin/settings/live-tv",
  );
  expect(await screen.findByText(/Selected collections are visible now/)).toBeVisible();
});

it("reads the settings again after an allowance is saved, for the counts the restrict warning gives", async () => {
  const settingsRead = "GET /api/v2/admin/tv/settings";
  serve({
    [settingsRead]: (options) => reply(options, SETTINGS, { ETag: '"s1"' }),
    [GROUP_ACCESS]: (options) => reply(options, allowances("restricted", []), { ETag: '"a1"' }),
    [GROUP_WRITE]: (options) =>
      reply(options, allowances("restricted", [{ kind: "all" }]), { ETag: '"a2"' }),
  });
  renderTvPage(
    <>
      <LiveTvSettings />
      <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />
    </>,
  );
  await screen.findByRole("combobox", { name: "Live access" });
  fireEvent.click(await screen.findByRole("combobox", { name: "Allow" }));
  fireEvent.click(await screen.findByRole("option", { name: "All channels" }));
  const reads = sentAll(settingsRead).length;
  fireEvent.click(screen.getByRole("button", { name: "Add" }));
  await waitFor(() => expect(sentAll(settingsRead).length).toBeGreaterThan(reads));
});

it("shows a card that cannot be read with a way to read it again", async () => {
  let reads = 0;
  serve({
    [GROUP_ACCESS]: (options) =>
      reads++ === 0
        ? Promise.reject(v2Problem(503, "dependency_unavailable", "Try later."))
        : reply(options, allowances("restricted", []), { ETag: '"a1"' }),
  });
  renderTvPage(
    <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />,
  );
  const alert = await screen.findByRole("alert");
  // The server's reason, where it gives one.
  expect(alert).toHaveTextContent("Try later.");
  fireEvent.click(within(alert).getByRole("button", { name: "Try again" }));
  expect(await screen.findByText("No permissions added.")).toBeVisible();
});

it("shows a refreshed mode during an edit and warns before removing a renewed grant", async () => {
  const client = new QueryClient();
  let mode = "everyone";
  let renewed = false;
  serve({
    [GROUP_ACCESS]: (options) => {
      const data = allowances(mode, [{ kind: "all" }]);
      if (renewed) data.allowances[0]!.granted_at = "2026-12-02T00:00:00.000Z";
      return reply(options, data, { ETag: renewed ? '"b"' : '"a"' });
    },
    [GROUP_WRITE]: () =>
      Promise.reject(
        renewed
          ? v2Problem(412, "precondition_failed", "Changed.")
          : v2Problem(503, "dependency_unavailable", "Try later."),
      ),
  });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <SubjectCard subject={{ kind: "group", groupId: "3" }} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  const notice = /These permissions apply when access is/;
  expect(await screen.findByText(notice)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Remove All channels" }));
  expect(await screen.findByText("Try later.")).toBeVisible();
  mode = "restricted";
  await act(async () => {
    await client.refetchQueries();
  });
  await waitFor(() => expect(screen.queryByText(notice)).toBeNull());
  renewed = true;
  fireEvent.click(screen.getByRole("button", { name: "Save permissions" }));
  expect(await screen.findByText(/Another admin also edited All channels/)).toBeVisible();
});
