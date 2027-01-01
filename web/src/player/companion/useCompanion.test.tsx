import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { useCompanion } from "./useCompanion";

const mocks = vi.hoisted(() => ({ v2: vi.fn() }));

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));

interface Line {
  text: string;
  start_seconds: number;
  end_seconds: number;
}

/** What the server answers: the Watch Companion capability and the Just said read. */
function serve(
  lines: Line[],
  capability: { state?: string; allowed?: boolean } = {},
  answer: { fallback?: boolean; language?: string } = {},
) {
  mocks.v2.mockImplementation(async (operation: string) => {
    switch (operation) {
      case "GET /api/v2/capabilities/watch-companion":
        return {
          state: "available",
          allowed: true,
          just_said: true,
          recaps: false,
          revision: "r1",
          ...capability,
        };
      case "GET /api/v2/watch/{id}/dialogue/lines":
        return { state: "ready", fallback: false, language: "en", lines, ...answer };
      default:
        throw new Error(`unexpected request ${operation}`);
    }
  });
}

const shout: Line = { text: "North crew, you're late.", start_seconds: 1192.5, end_seconds: 1194 };
const OPEN_BUTTON = { name: "Open Watch Companion" };

function Harness({ canReplay, onReplay }: { canReplay: boolean; onReplay: (s: number) => void }) {
  const companion = useCompanion({
    contentId: "episode:s12e10",
    fileId: 48213,
    currentTime: 1212.9,
    subtitleLanguage: "en",
    canReplay,
    onReplay,
    enabled: true,
    profileId: "profile-1",
    reportCurrentProgress: () => Promise.reject(new Error("no progress report")),
  });
  return (
    <>
      {companion.button}
      {companion.panel}
    </>
  );
}

function renderCompanion({ canReplay = true, onReplay = vi.fn() } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const rendered = render(
    <QueryClientProvider client={client}>
      <Harness canReplay={canReplay} onReplay={onReplay} />
    </QueryClientProvider>,
  );
  return { client, onReplay, ...rendered };
}

beforeEach(() => {
  mocks.v2.mockReset();
});

describe("Watch Companion panel in the player", () => {
  // The button and the panel are for viewers the server offers the companion to:
  // not when the server has dialogue off, and not for a session it refuses.
  it.each([
    ["the server has dialogue off", { state: "disabled" }],
    ["the session may not use it", { allowed: false }],
  ])("offers no button or panel when %s", async (_why, capability) => {
    serve([], capability);
    const { client, container } = renderCompanion();

    await waitFor(() =>
      expect(mocks.v2).toHaveBeenCalledWith(
        "GET /api/v2/capabilities/watch-companion",
        expect.anything(),
      ),
    );
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(screen.queryByRole("button", OPEN_BUTTON)).not.toBeInTheDocument();
    expect(container.querySelector("#watch-companion-panel")).toBeNull();
  });

  // A replay starts one second before the line, so its first words are heard,
  // and the read names the file, the playhead the panel opened at and the track.
  it("replays a line from one second before it", async () => {
    serve([shout]);
    const user = userEvent.setup();
    const { onReplay } = renderCompanion();

    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    await user.click(await screen.findByRole("button", { name: /^Replay from 19:52/ }));

    expect(onReplay.mock.calls).toEqual([[1191.5]]);
    expect(mocks.v2).toHaveBeenCalledWith(
      "GET /api/v2/watch/{id}/dialogue/lines",
      expect.objectContaining({
        path: { id: "episode:s12e10" },
        query: { file_id: "48213", at: 1212, language: "en" },
      }),
    );
  });

  // With no subtitle track on and no subtitle language on the profile, the server reads the
  // file's own text, English first, and says which language it fell back to.
  it("says which language the lines are from when the server fell back to it", async () => {
    serve([shout], {}, { fallback: true, language: "en" });
    const user = userEvent.setup();
    renderCompanion();

    await user.click(await screen.findByRole("button", OPEN_BUTTON));

    expect(await screen.findByText("Before 20:12 · From English subtitles")).toBeInTheDocument();
  });

  // A Watch Party guest cannot seek: the lines are there to read, with no replay.
  it("shows a Watch Party guest the lines as text, with no replay", async () => {
    serve([shout]);
    const user = userEvent.setup();
    renderCompanion({ canReplay: false });

    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    await screen.findByText(shout.text);

    expect(screen.queryByRole("button", { name: /^Replay from/ })).not.toBeInTheDocument();
  });
});
