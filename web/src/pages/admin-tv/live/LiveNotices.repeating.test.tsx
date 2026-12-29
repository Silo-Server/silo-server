// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { LiveRepeatingClipNotice } from "./LiveNotices";

const state = vi.hoisted(() => ({ resting: [] as unknown[] }));

vi.mock("./liveQueries", () => ({
  useAdminTvStreams: () => ({ data: { ingests: [], viewers: [], resting: state.resting } }),
  useAdminTvSources: () => ({ data: [] }),
  useAdminTvGuideSources: () => ({ data: [] }),
}));

const resting = (source: string, reason: string) => ({
  channel_id: "ch-1",
  source_id: source,
  reason,
  failures: 1,
  since: "2026-12-10T09:00:00Z",
  until: "2026-12-10T09:00:30Z",
});

beforeEach(() => {
  state.resting = [];
});
afterEach(cleanup);

it("says the source sends a repeating clip, and what that usually means, while a channel of it rests so", () => {
  state.resting = [resting("src-1", "repeating_clip")];
  render(<LiveRepeatingClipNotice sourceId="src-1" />);
  expect(screen.getByRole("status").textContent).toMatch(
    /repeating placeholder clip instead of live video.*expired or at its connection limit/,
  );
});

it("says nothing for another source's clip or a channel resting for another reason", () => {
  state.resting = [resting("src-2", "repeating_clip"), resting("src-1", "packager_failed")];
  const { container } = render(<LiveRepeatingClipNotice sourceId="src-1" />);
  expect(container.textContent).toBe("");
});
