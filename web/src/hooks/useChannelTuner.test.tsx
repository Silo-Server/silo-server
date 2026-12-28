import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { TVTune } from "@/api/v2/tv";
import {
  applyTVFrame,
  currentLineupRevision,
  lineupTicket,
  noteLineupRevision,
} from "@/hooks/queries/tv";
import { useChannelTuner } from "./useChannelTuner";

const api = vi.hoisted(() => ({
  /** The lineup each tune is answered for, by its turn (1, 2, ...); the last one after. */
  revisions: [] as string[],
  /** Held back until a test lets it through: the first tune. */
  firstGate: null as Promise<void> | null,
  calls: 0,
}));
vi.mock("@/api/v2/tv", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/tv")>()),
  tuneTVChannel: async (): Promise<TVTune> => {
    const turn = ++api.calls;
    // The lineup the server had when the tune was made.
    const revision = api.revisions[Math.min(turn, api.revisions.length) - 1]!;
    if (turn === 1) await api.firstGate;
    const now = Date.now();
    return {
      status: "on_air",
      mode: "scheduled",
      server_time: new Date(now).toISOString(),
      lineup_revision: revision,
      file_id: String(turn),
      start_position_seconds: 60,
      slot_end_at: new Date(now + 30 * 60_000).toISOString(),
      program: {
        id: `p-${turn}`,
        channel_id: "ch-1",
        title: `Program ${turn}`,
        start_at: new Date(now - 60_000).toISOString(),
        end_at: new Date(now + 30 * 60_000).toISOString(),
        categories: [],
        is_live: false,
        is_new: false,
      },
    };
  },
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));

beforeEach(() => {
  api.revisions = [];
  api.firstGate = null;
  api.calls = 0;
});

function tuned(queryClient: QueryClient) {
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  const published: string[] = [];
  const view = renderHook(
    () => {
      const tuner = useChannelTuner("ch-1");
      const state = tuner.state;
      if (state?.status === "on_air" && published.at(-1) !== state.tune.program.id) {
        published.push(state.tune.program.id);
      }
      return tuner;
    },
    { wrapper },
  );
  return { view, published };
}

describe("a tune answered for the lineup before", () => {
  it("is played at once, and does not take the lineup back", async () => {
    // A tune names what the channel plays; a lineup change elsewhere (a star,
    // a collection) does not make that wrong, and a second tune would only
    // delay the picture. A channel taken away is said by the server.
    const queryClient = new QueryClient();
    applyTVFrame(queryClient, "profile-1", "snapshot", { data: { lineup_revision: "rev-1" } });
    let release!: () => void;
    api.firstGate = new Promise<void>((resolve) => {
      release = resolve;
    });
    api.revisions = ["rev-1", "rev-2"];
    const { published } = tuned(queryClient);
    await waitFor(() => expect(api.calls).toBe(1));

    // Another read finds the lineup moved while the tune is on its way (no event).
    act(() => {
      noteLineupRevision(queryClient, "profile-1", "rev-2", lineupTicket(queryClient, "profile-1"));
    });
    act(() => release());

    await waitFor(() => expect(published).toEqual(["p-1"]));
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    expect(api.calls).toBe(1);
    expect(currentLineupRevision(queryClient, "profile-1")).toBe("rev-2");
  });
});
