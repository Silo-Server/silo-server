import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { resetVisitPromptsForTest } from "@/lib/onboardingPrompts";
import {
  WatchPlaybackControllerContext,
  type WatchPlaybackControllerValue,
} from "@/playback/watchPlaybackContext";
import { OnboardingGate } from "./OnboardingGate";

const fixture = vi.hoisted(() => ({ audiobook: null as { activeRequest: object } | null }));

vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ profile: { id: "p1" } }) }));
vi.mock("@/pages/audiobooks/player/audiobookPlaybackContext", () => ({
  useAudiobookPlaybackController: () => fixture.audiobook,
}));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingCapabilities: () => ({ data: { compact_flow: true, tasks: true } }),
  useOnboardingState: () => ({ data: { tour_id: "core-2026-07", done: false } }),
  useOnboardingFlow: () => ({}),
  useCompactOnboardingFlow: () => ({
    isSuccess: true,
    isFetching: false,
    dataUpdatedAt: Number.MAX_SAFE_INTEGER,
    refetch: () => undefined,
    data: {
      version: 1,
      tour_id: "core-2026-07",
      steps: [{ id: "introduction", kind: "sheet" }],
    },
  }),
}));
// A sheet with a draft of its own, hidden (not unmounted) while suspended.
vi.mock("./IntroSheet", async () => {
  const { useState } = await import("react");
  return {
    IntroSheet: ({ suspended }: { suspended?: boolean }) => {
      const [draft, setDraft] = useState("");
      if (suspended) return null;
      return (
        <div role="dialog" aria-label="Introduction">
          <input aria-label="Draft" value={draft} onChange={(e) => setDraft(e.target.value)} />
        </div>
      );
    },
  };
});

beforeEach(() => {
  resetVisitPromptsForTest();
  fixture.audiobook = null;
});
afterEach(cleanup);

function gate(watchRequest: object | null) {
  const controller = {
    state: { request: watchRequest },
  } as unknown as WatchPlaybackControllerValue;
  return (
    <MemoryRouter>
      <WatchPlaybackControllerContext.Provider value={controller}>
        <OnboardingGate>
          <h1>Home</h1>
        </OnboardingGate>
      </WatchPlaybackControllerContext.Provider>
    </MemoryRouter>
  );
}

function renderGate(watchRequest: object | null) {
  return render(gate(watchRequest));
}

it("opens the introduction on Home when nothing is playing", async () => {
  renderGate(null);
  expect(await screen.findByRole("dialog", { name: "Introduction" })).toBeInTheDocument();
});

it("never covers a video minimized to the background bar", async () => {
  renderGate({ requestKey: "r1" });
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

it("never covers an audiobook that is playing", async () => {
  fixture.audiobook = { activeRequest: { requestKey: 1 } };
  renderGate(null);
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
});

it("hides the introduction while a video plays and brings back its draft", async () => {
  const view = renderGate(null);
  fireEvent.change(await screen.findByRole("textbox", { name: "Draft" }), {
    target: { value: "4K" },
  });
  view.rerender(gate({ requestKey: "r1" }));
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  view.rerender(gate(null));
  expect(screen.getByRole("textbox", { name: "Draft" })).toHaveValue("4K");
});
