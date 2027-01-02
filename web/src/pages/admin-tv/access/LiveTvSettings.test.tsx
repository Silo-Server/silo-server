// @vitest-environment jsdom
import { SETTINGS, serve, sentAll } from "./adminTvAccess.test-support";

import { fireEvent, screen, waitFor } from "@testing-library/react";
import { expect, it } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import LiveTvSettings from "@/pages/admin-settings/LiveTvSettings";

import { renderTvPage, reply } from "../adminTv.test-support";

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

it("leaves nothing to save, and says nothing changed under it, when another admin made the same change", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  let reads = 0;
  serve({
    "GET /api/v2/admin/tv/settings": (options) =>
      reads++ === 0
        ? reply(options, SETTINGS, { ETag: '"s1"' })
        : reply(options, { ...SETTINGS, live_enabled: false }, { ETag: '"s2"' }),
    [patch]: () => Promise.reject(v2Problem(412, "precondition_failed", "Changed.")),
  });
  renderTvPage(<LiveTvSettings />);
  const live = await screen.findByRole("switch", { name: "Enable live sources" });
  fireEvent.click(live);
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
  expect(screen.queryByText(/Settings were updated elsewhere/)).toBeNull();
  expect(live).not.toBeChecked();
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
  expect(await screen.findByRole("switch", { name: "Enable Live" })).toBeVisible();
});
