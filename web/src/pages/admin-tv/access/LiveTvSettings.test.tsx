// @vitest-environment jsdom
import { SETTINGS, serve, sentAll, allowances, pick } from "./adminTvAccess.test-support";

import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { expect, it } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import LiveTvSettings from "@/pages/admin-settings/LiveTvSettings";

import { renderTvPage, reply } from "../adminTv.test-support";
import { TvAllowancesCard } from "./TvAllowancesCard";

it("saves rewind minutes as seconds and keeps only the user's edit after a conflict", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  let reads = 0;
  let writes = 0;
  const latest = { ...SETTINGS, live_enabled: false };
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reads++ === 0
        ? reply(options, SETTINGS, { ETag: '"s1"' })
        : reply(options, latest, { ETag: '"s2"' }),
    [patch]: (options) =>
      writes++ === 0
        ? Promise.reject(v2Problem(412, "precondition_failed", "Changed."))
        : reply(options, latest, { ETag: '"s3"' }),
  });
  renderTvPage(<LiveTvSettings />);
  const timeshift = await screen.findByRole("spinbutton", { name: /Rewind duration/ });
  expect(timeshift).toHaveValue(30);
  fireEvent.change(timeshift, { target: { value: "61" } });
  expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  fireEvent.change(timeshift, { target: { value: "12" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await screen.findByText(/Settings were updated elsewhere/);
  expect(screen.getByRole("switch", { name: "Enable live sources" })).not.toBeChecked();
  expect(timeshift).toHaveValue(12);
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(sentAll(patch)).toHaveLength(2));
  expect(sentAll(patch)[1]?.body).toEqual({
    timeshift_window_seconds: 720,
  });
  expect(sentAll(patch)[1]?.headers).toEqual({ "If-Match": '"s2"' });
});

it("hides the source groups from viewers, which a server that does not say so shows", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  serve({
    "GET /api/v2/admin/tv/settings": (options) => reply(options, SETTINGS, { ETag: '"s1"' }),
    [patch]: (options) =>
      reply(options, { ...SETTINGS, show_source_groups: false }, { ETag: '"s2"' }),
  });
  renderTvPage(<LiveTvSettings />);
  const groups = await screen.findByRole("switch", { name: "Show source groups in the guide" });
  expect(groups).toBeChecked();
  fireEvent.click(groups);
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(sentAll(patch)).toHaveLength(1));
  expect(sentAll(patch)[0]?.body).toEqual({ show_source_groups: false });
  await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
  expect(groups).not.toBeChecked();
});

it("shows which tied channel would stop, as the server says it, for either choice", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  const viewer = (session: string, ingest: string, channel: string) => ({
    session_id: session,
    ingest_id: ingest,
    channel_id: channel,
    channel_name: channel,
    state: "ready",
  });
  serve({
    "GET /api/v2/admin/tv/settings": (options) => reply(options, SETTINGS, { ETag: '"s1"' }),
    [patch]: (options) =>
      reply(options, { ...SETTINGS, live_tie_break: "oldest" }, { ETag: '"s2"' }),
    "GET /api/v2/admin/tv/sources": (options) =>
      reply(options, { items: [{ id: "src-1", name: "Antenna", kind: "playlist" }] }),
    "GET /api/v2/admin/tv/streams": (options) =>
      reply(options, {
        ingests: [
          {
            id: "in-1",
            channel_id: "Movies",
            source_id: "src-1",
            started_at: "2026-12-10T19:00:00Z",
          },
          {
            id: "in-2",
            channel_id: "Kids",
            source_id: "src-1",
            started_at: "2026-12-10T20:30:00Z",
          },
        ],
        viewers: [
          viewer("s1", "in-1", "Movies"),
          viewer("s2", "in-1", "Movies"),
          viewer("s3", "in-2", "Kids"),
        ],
        resting: [],
        first_to_stop: [
          {
            source_id: "src-1",
            stream_kind: "conditional",
            stream_priority: 10,
            tied_ingest_ids: ["in-1", "in-2"],
            fewest_viewers_ingest_id: "in-2",
            oldest_ingest_id: "in-1",
          },
        ],
        scratch_bytes: 0,
        scratch_budget_bytes: 0,
      }),
  });
  renderTvPage(<LiveTvSettings />);
  expect(await screen.findByText(/needs a connection on Antenna/)).toBeVisible();
  expect(screen.getByText("Kids stops because it has the fewest viewers.")).toBeVisible();
  fireEvent.keyDown(screen.getByRole("combobox", { name: "Channel to stop in a tie" }), {
    key: "Enter",
  });
  fireEvent.click(await screen.findByRole("option", { name: "Started first" }));
  expect(
    screen.getByText("Movies stops because it started first. This interrupts 2 viewers."),
  ).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(sentAll(patch)).toHaveLength(1));
  expect(sentAll(patch)[0]?.body).toEqual({ live_tie_break: "oldest" });
});

it("asks before restricting Live, with counts read when it asks", async () => {
  const read = "GET /api/v2/admin/tv/settings";
  const patch = "PATCH /api/v2/admin/tv/settings";
  let reads = 0;
  serve({
    // The page's read is old; the question's read has the counts as they are now.
    [read]: (options) =>
      reply(
        options,
        {
          ...SETTINGS,
          restricted_access:
            reads++ === 0 ? { accounts: 9, administrators: 9 } : { accounts: 3, administrators: 1 },
        },
        { ETag: '"s1"' },
      ),
    [patch]: (options) =>
      reply(options, { ...SETTINGS, access_mode: "restricted" }, { ETag: '"s2"' }),
  });
  renderTvPage(<LiveTvSettings />);

  fireEvent.click(await screen.findByRole("combobox", { name: "Live access" }));
  fireEvent.click(await screen.findByRole("option", { name: "Restricted" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));

  const dialog = await screen.findByRole("alertdialog");
  // The result first: of the accounts that can sign in, all but those who keep it.
  expect(
    await within(dialog).findByText(/7 of 11 accounts will lose access to Live/),
  ).toBeVisible();
  expect(dialog).toHaveTextContent(
    /3 accounts keep access via group, account, or profile permissions/,
  );
  expect(dialog).toHaveTextContent(/1 administrator keeps access automatically/);
  expect(sentAll(patch)).toHaveLength(0);
  fireEvent.click(within(dialog).getByRole("button", { name: "Restrict access" }));
  await waitFor(() => expect(sentAll(patch)).toHaveLength(1));
  expect(sentAll(patch)[0]).toMatchObject({
    body: { access_mode: "restricted" },
    headers: { "If-Match": '"s1"' },
  });
});

it("warns that only administrators keep Live when nobody has an allowance", async () => {
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reply(
        options,
        { ...SETTINGS, restricted_access: { accounts: 0, administrators: 2 } },
        { ETag: '"s1"' },
      ),
  });
  renderTvPage(<LiveTvSettings />);
  fireEvent.click(await screen.findByRole("combobox", { name: "Live access" }));
  fireEvent.click(await screen.findByRole("option", { name: "Restricted" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByText(/9 of 11 accounts will lose access to Live/)).toBeVisible();
  expect(screen.getByRole("alertdialog")).not.toHaveTextContent(/via group, account, or profile/);
});

it("does not let a restriction be confirmed while its counts cannot be read, and reads them again", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  let reads = 0;
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reads++ === 1
        ? Promise.reject(v2Problem(503, "dependency_unavailable", "Try later."))
        : reply(
            options,
            { ...SETTINGS, restricted_access: { accounts: 1, administrators: 1 } },
            { ETag: '"s1"' },
          ),
    [patch]: (options) =>
      reply(options, { ...SETTINGS, access_mode: "restricted" }, { ETag: '"s2"' }),
  });
  renderTvPage(<LiveTvSettings />);
  fireEvent.click(await screen.findByRole("combobox", { name: "Live access" }));
  fireEvent.click(await screen.findByRole("option", { name: "Restricted" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  const dialog = await screen.findByRole("alertdialog");
  expect(
    await within(dialog).findByText(/Could not count accounts with Live access/),
  ).toBeVisible();
  fireEvent.click(within(dialog).getByRole("button", { name: "Try again" }));
  expect(
    await within(dialog).findByText(/9 of 11 accounts will lose access to Live/),
  ).toBeVisible();
  expect(sentAll(patch)).toHaveLength(0);
});

it("shows the counts of the latest read when an earlier one finishes after it", async () => {
  const answers: Array<(accounts: number) => void> = [];
  let reads = 0;
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reads++ === 0
        ? reply(options, SETTINGS, { ETag: '"s1"' })
        : new Promise((resolve) =>
            answers.push((accounts) =>
              resolve(
                reply(
                  options,
                  { ...SETTINGS, restricted_access: { accounts, administrators: 1 } },
                  { ETag: '"s1"' },
                ),
              ),
            ),
          ),
  });
  renderTvPage(<LiveTvSettings />);
  fireEvent.click(await screen.findByRole("combobox", { name: "Live access" }));
  fireEvent.click(await screen.findByRole("option", { name: "Restricted" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  fireEvent.click(
    within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Cancel" }),
  );
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  const dialog = await screen.findByRole("alertdialog");
  await waitFor(() => expect(answers).toHaveLength(2));
  answers[1]!(2);
  expect(await within(dialog).findByText(/8 of 11 accounts will lose access/)).toBeVisible();
  await act(async () => answers[0]!(7));
  expect(within(dialog).getByText(/8 of 11 accounts will lose access/)).toBeVisible();
  expect(within(dialog).queryByText(/3 of 11 accounts will lose access/)).toBeNull();
});

it("leaves nothing to save, and says nothing changed under it, when another admin made the same change", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  let reads = 0;
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reads++ === 0
        ? reply(options, SETTINGS, { ETag: '"s1"' })
        : reply(options, { ...SETTINGS, access_mode: "restricted" }, { ETag: '"s2"' }),
    [patch]: () => Promise.reject(v2Problem(412, "precondition_failed", "Changed.")),
  });
  renderTvPage(<LiveTvSettings />);
  fireEvent.click(await screen.findByRole("combobox", { name: "Live access" }));
  fireEvent.click(await screen.findByRole("option", { name: "Restricted" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  fireEvent.click(
    within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Restrict access" }),
  );
  await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
  expect(screen.queryByText(/Settings were updated elsewhere/)).toBeNull();
  expect(screen.getByRole("combobox", { name: "Live access" })).toHaveTextContent("Restricted");
});

it("reads the settings again when they could not be read", async () => {
  let reads = 0;
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reads++ === 0
        ? Promise.reject(v2Problem(503, "dependency_unavailable", "Try later."))
        : reply(options, SETTINGS, { ETag: '"s1"' }),
  });
  renderTvPage(<LiveTvSettings />);
  fireEvent.click(await screen.findByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("combobox", { name: "Live access" })).toBeVisible();
});

it("opens access again without asking, and drops the access reads that carry the old mode", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reply(options, { ...SETTINGS, access_mode: "restricted" }, { ETag: '"s1"' }),
    [patch]: (options) => reply(options, SETTINGS, { ETag: '"s2"' }),
    "GET /api/v2/admin/tv/access/groups/{group_id}": (options) =>
      reply(options, allowances("restricted", []), { ETag: '"a1"' }),
  });
  renderTvPage(
    <>
      <LiveTvSettings />
      <TvAllowancesCard subject={{ kind: "group", groupId: "3" }} description="Group channels" />
    </>,
  );
  await screen.findByText("No permissions added.");
  const accessReads = sentAll("GET /api/v2/admin/tv/access/groups/{group_id}").length;
  fireEvent.click(await screen.findByRole("combobox", { name: "Live access" }));
  fireEvent.click(await screen.findByRole("option", { name: "Everyone" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(sentAll(patch)).toHaveLength(1));
  expect(sentAll(patch)[0]).toMatchObject({ body: { access_mode: "everyone" } });
  expect(screen.queryByRole("alertdialog")).toBeNull();
  await waitFor(() =>
    expect(sentAll("GET /api/v2/admin/tv/access/groups/{group_id}").length).toBeGreaterThan(
      accessReads,
    ),
  );
});

it("keeps only this admin's change when the settings changed elsewhere", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  let reads = 0;
  let patches = 0;
  serve({
    // Another admin turned Live off meanwhile.
    "GET /api/v2/admin/tv/settings": (options) =>
      reads++ === 0
        ? reply(options, SETTINGS, { ETag: '"s1"' })
        : reply(options, { ...SETTINGS, enabled: false }, { ETag: '"s2"' }),
    [patch]: (options) =>
      patches++ === 0
        ? Promise.reject(v2Problem(412, "precondition_failed", "Changed."))
        : reply(
            options,
            { ...SETTINGS, enabled: false, access_mode: "restricted" },
            { ETag: '"s3"' },
          ),
  });
  renderTvPage(<LiveTvSettings />);
  fireEvent.click(await screen.findByRole("combobox", { name: "Live access" }));
  fireEvent.click(await screen.findByRole("option", { name: "Restricted" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  fireEvent.click(
    within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Restrict access" }),
  );
  expect(await screen.findByText(/Settings were updated elsewhere/)).toBeVisible();
  // The other admin's switch position shows; this admin's mode is kept.
  expect(screen.getByRole("switch", { name: "Enable Live" })).not.toBeChecked();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  fireEvent.click(
    within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Restrict access" }),
  );
  await waitFor(() => expect(sentAll(patch)).toHaveLength(2));
  expect(sentAll(patch)[1]).toEqual(
    expect.objectContaining({
      body: { access_mode: "restricted" },
      headers: { "If-Match": '"s2"' },
    }),
  );
});

it.each([
  ["no guide rates a program", 0, true],
  ["a guide rates some", 3, false],
  ["the server does not say", undefined, false],
])("explains channels without a rating when %s", async (_, rated, unratedGuide) => {
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reply(
        options,
        { ...SETTINGS, unrated_live_channel_count: 40, guide_rated_live_channel_count: rated },
        { ETag: '"s1"' },
      ),
  });
  renderTvPage(<LiveTvSettings />);
  const note = await screen.findByText(/^40 enabled live channels have no rating/);
  expect(/Your guide data has no ratings/.test(note.textContent ?? "")).toBe(unratedGuide);
});

const PICTURES = {
  program_image_storage: "server",
  program_image_dir: "",
  program_image_saving: "ahead",
  program_image_max_bytes: 512 * 1024 ** 2,
};
const IMAGES = {
  running: true,
  storage: "server",
  bucket_available: true,
  dir: "/data/pictures",
  dir_source: "default",
  default_dir: "/data/pictures",
  dir_locked: false,
  restart_required: false,
  image_count: 2,
  used_bytes: 3 * 1024 ** 2,
};

it("shows the server's reason at the folder it refused, and keeps the edit", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  const detail = "This folder is read-only.";
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reply(options, { ...SETTINGS, ...PICTURES }, { ETag: '"s1"' }),
    "GET /api/v2/admin/tv/program-images": () => IMAGES,
    [patch]: () =>
      Promise.reject(
        v2Problem(422, "validation_failed", "Invalid.", {
          errors: [{ location: "body.program_image_dir", code: "invalid", detail }],
        }),
      ),
  });
  renderTvPage(<LiveTvSettings />);
  const folder = await screen.findByRole("textbox", { name: "Folder" });
  fireEvent.change(folder, { target: { value: " /media/pictures " } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(folder).toHaveAccessibleDescription(expect.stringContaining(detail)));
  expect(screen.getAllByRole("alert")).toHaveLength(1);
  expect(sentAll(patch)[0]?.body).toEqual({ program_image_dir: "/media/pictures" });
  expect(screen.getByRole("button", { name: "Save" })).toBeEnabled();
});

it("gives up saving ahead, and a folder typed before, with a switch to the bucket", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reply(options, { ...SETTINGS, ...PICTURES }, { ETag: '"s1"' }),
    "GET /api/v2/admin/tv/program-images": () => IMAGES,
    [patch]: (options) =>
      reply(options, { ...SETTINGS, ...PICTURES, program_image_storage: "bucket" }),
  });
  renderTvPage(<LiveTvSettings />);
  await screen.findByText("3.0 MB in 2 pictures");
  fireEvent.change(screen.getByRole("textbox", { name: "Folder" }), { target: { value: "/x" } });
  await pick("Save pictures to", "Storage bucket");
  expect(screen.queryByRole("textbox", { name: "Folder" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(sentAll(patch)).toHaveLength(1));
  expect(sentAll(patch)[0]?.body).toEqual({
    program_image_storage: "bucket",
    program_image_saving: "viewed",
  });
});

it("lets a folder name continue the saved one with a space, and saves the limit in bytes", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  const stored = { ...SETTINGS, ...PICTURES, program_image_dir: "/media/guide" };
  serve({
    "GET /api/v2/admin/tv/settings": (options) => reply(options, stored, { ETag: '"s1"' }),
    "GET /api/v2/admin/tv/program-images": () => IMAGES,
    [patch]: (options) => reply(options, stored, { ETag: '"s2"' }),
  });
  renderTvPage(<LiveTvSettings />);
  const folder = await screen.findByRole("textbox", { name: "Folder" });
  fireEvent.change(folder, { target: { value: "/media/guide " } });
  expect(folder).toHaveValue("/media/guide ");
  fireEvent.change(folder, { target: { value: "/media/guide pictures" } });
  const limit = screen.getByRole("spinbutton", { name: "Storage limit" });
  fireEvent.change(limit, { target: { value: "63" } });
  expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
  fireEvent.change(limit, { target: { value: "1024" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(sentAll(patch)).toHaveLength(1));
  expect(sentAll(patch)[0]?.body).toEqual({
    program_image_dir: "/media/guide pictures",
    program_image_max_bytes: 1024 ** 3,
  });
});

it.each([
  ["a conflict", v2Problem(412, "precondition_failed", "Changed.")],
  [
    "a refusal",
    v2Problem(422, "validation_failed", "Invalid.", {
      errors: [{ location: "body.program_image_saving", code: "invalid", detail: "Not ahead." }],
    }),
  ],
])("says that a switch to the bucket elsewhere undid the edit, after %s", async (_, problem) => {
  const stored = { ...SETTINGS, ...PICTURES, program_image_saving: "viewed" };
  let changed = false;
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      changed
        ? reply(options, { ...stored, program_image_storage: "bucket" }, { ETag: '"s2"' })
        : reply(options, stored, { ETag: '"s1"' }),
    "GET /api/v2/admin/tv/program-images": () => ({ ...IMAGES, restart_required: changed }),
    "PATCH /api/v2/admin/tv/settings": () => {
      changed = true;
      return Promise.reject(problem);
    },
  });
  renderTvPage(<LiveTvSettings />);
  await screen.findByText("3.0 MB in 2 pictures");
  await pick("Save guide pictures", "Ahead of time");
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(/^Someone else changed this/);
  expect(screen.getByRole("combobox", { name: "Save pictures to" })).toHaveTextContent(
    "Storage bucket",
  );
  await screen.findByText("Restart Silo to start using the new location.");
  expect(screen.queryByText(/were reapplied/)).toBeNull();
});
