import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { OnboardingState, OnboardingTask } from "@/api/v2/onboarding";
import { claimVisitPrompt, resetVisitPromptsForTest } from "@/lib/onboardingPrompts";
import { FinishSetupCard } from "./FinishSetupCard";
import { finishSetupReason } from "./finishSetup";

const fixture = vi.hoisted(() => ({
  state: undefined as Partial<OnboardingState> | undefined,
  tasks: [] as Partial<OnboardingTask>[],
  write: vi.fn(),
  flow: {} as Record<string, unknown>,
  sheetBroken: false,
}));

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p1" } }),
}));
vi.mock("./IntroSheet", () => ({
  IntroSheet: () => {
    // Stands in for a sheet whose code failed to load.
    if (fixture.sheetBroken) throw new Error("Failed to fetch dynamically imported module");
    return <div role="dialog" aria-label="Introduction" />;
  },
}));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingCapabilities: () => ({ data: { compact_flow: true, tasks: true } }),
  useOnboardingState: () => ({ data: fixture.state }),
  useOnboardingTasks: () => ({ data: fixture.tasks }),
  useWriteOnboardingTask: () => ({ mutate: fixture.write }),
  useCompactOnboardingFlow: () => fixture.flow,
}));

const task = (id: string, state: OnboardingTask["state"], surface?: "web" | "tv") =>
  ({ id, state, surface, updated_at: "2026-12-19T00:00:00Z" }) as OnboardingTask;

describe("finishSetupReason", () => {
  it.each([
    ["never seen", { done: false, last_step: "" }, [], null],
    ["interrupted", { done: false, last_step: "introduction" }, [], "interrupted"],
    ["skipped", { done: true, last_step: "introduction" }, [], null],
    [
      "interrupted, card dismissed",
      { done: false, last_step: "introduction" },
      [task("tip.finish_setup", "dismissed", "web")],
      null,
    ],
    [
      "interrupted, answered elsewhere",
      { done: false, last_step: "introduction" },
      [task("playback_preferences", "answered", "web")],
      null,
    ],
    [
      "skipped, then a TV deferred preferences",
      { done: true, last_step: "introduction", skipped_at: "2026-12-19T00:00:00Z" },
      [task("playback_preferences", "deferred", "tv")],
      null,
    ],
    [
      "finished on the web while the choices were still being saved",
      { done: true, last_step: "introduction", completed_at: "2026-12-19T00:00:00Z" },
      [task("playback_preferences", "deferred", "web")],
      "deferred",
    ],
    [
      "finished on a TV that deferred preferences",
      { done: true, last_step: "" },
      [task("playback_preferences", "deferred", "tv")],
      "deferred",
    ],
  ] as const)("%s", (_, state, tasks, want) => {
    expect(finishSetupReason(state, [...tasks])).toBe(want);
  });
});

describe("FinishSetupCard", () => {
  beforeEach(() => {
    resetVisitPromptsForTest();
    fixture.sheetBroken = false;
    fixture.flow = {};
  });
  afterEach(() => {
    cleanup();
    vi.clearAllMocks();
  });

  const renderCard = () =>
    render(
      <MemoryRouter>
        <FinishSetupCard />
      </MemoryRouter>,
    );

  it("shows after an interrupted introduction and writes its tip when dismissed", () => {
    fixture.state = { done: false, last_step: "introduction" };
    fixture.tasks = [];
    renderCard();
    expect(screen.getByRole("heading", { name: "Finish setting up" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(fixture.write).toHaveBeenCalledWith({ id: "tip.finish_setup", state: "dismissed" });
    expect(screen.queryByRole("heading", { name: "Finish setting up" })).not.toBeInTheDocument();
  });

  it("stays until the introduction loads, and offers a retry when it can't", () => {
    fixture.state = { done: false, last_step: "introduction" };
    fixture.tasks = [];
    const refetch = vi.fn();
    fixture.flow = { isFetching: true, refetch };
    const view = renderCard();
    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    // Still loading: the card waits with its button busy.
    expect(screen.getByRole("heading", { name: "Finish setting up" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled();

    fixture.flow = { isFetching: false, isError: true, refetch };
    view.rerender(
      <MemoryRouter>
        <FinishSetupCard />
      </MemoryRouter>,
    );
    expect(screen.getByRole("alert")).toHaveTextContent("The introduction could not be loaded.");
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(refetch).toHaveBeenCalled();
  });

  it("opens the sheet once it loads", async () => {
    fixture.state = { done: false, last_step: "introduction" };
    fixture.tasks = [];
    fixture.flow = { isFetching: true, refetch: vi.fn() };
    const view = renderCard();
    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    fixture.flow = {
      isFetching: false,
      isSuccess: true,
      dataUpdatedAt: Number.MAX_SAFE_INTEGER,
      data: { tour_id: "core-2026-07", steps: [{ id: "introduction", kind: "sheet" }] },
      refetch: vi.fn(),
    };
    view.rerender(
      <MemoryRouter>
        <FinishSetupCard />
      </MemoryRouter>,
    );
    expect(await screen.findByRole("dialog", { name: "Introduction" })).toBeInTheDocument();
  });

  it("doesn't open the sheet after being dismissed while it loads", async () => {
    fixture.state = { done: false, last_step: "introduction" };
    fixture.tasks = [];
    fixture.flow = { isFetching: true, refetch: vi.fn() };
    const view = renderCard();
    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));

    // The read answers after the dismissal.
    fixture.flow = {
      isFetching: false,
      isSuccess: true,
      dataUpdatedAt: Number.MAX_SAFE_INTEGER,
      data: { tour_id: "core-2026-07", steps: [{ id: "introduction", kind: "sheet" }] },
      refetch: vi.fn(),
    };
    view.rerender(
      <MemoryRouter>
        <FinishSetupCard />
      </MemoryRouter>,
    );
    await expect(
      screen.findByRole("dialog", { name: "Introduction" }, { timeout: 300 }),
    ).rejects.toThrow();
    expect(screen.queryByTestId("finish-setup-card")).not.toBeInTheDocument();
  });

  it("stays dismissed for the visit when it remounts before the dismissal is saved", () => {
    fixture.state = { done: false, last_step: "introduction" };
    fixture.tasks = [];
    // The write never lands; the task list still shows nothing dismissed.
    const view = renderCard();
    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    view.unmount();
    renderCard();
    expect(screen.queryByTestId("finish-setup-card")).not.toBeInTheDocument();
    // The dismissed card keeps the visit's slot: no other prompt takes it.
    expect(claimVisitPrompt("tip.requests_after_empty_search")).toBe(false);
  });

  it("offers a retry when the sheet's code fails to load", async () => {
    fixture.state = { done: false, last_step: "introduction" };
    fixture.tasks = [];
    fixture.flow = {
      isFetching: false,
      isSuccess: true,
      dataUpdatedAt: Number.MAX_SAFE_INTEGER,
      data: { tour_id: "core-2026-07", steps: [{ id: "introduction", kind: "sheet" }] },
      refetch: vi.fn(),
    };
    fixture.sheetBroken = true;
    vi.spyOn(console, "error").mockImplementation(() => undefined);
    renderCard();
    fireEvent.click(screen.getByRole("button", { name: "Continue" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "The introduction could not be loaded.",
    );
    // The network is back; a retry loads the sheet.
    fixture.sheetBroken = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByRole("dialog", { name: "Introduction" })).toBeInTheDocument();
  });

  it("stays away after an explicit Skip", () => {
    fixture.state = { done: true, last_step: "introduction", skipped_at: "2026-12-19T00:00:00Z" };
    fixture.tasks = [];
    renderCard();
    expect(screen.queryByTestId("finish-setup-card")).not.toBeInTheDocument();
  });

  it("never stacks on another prompt in the same visit", () => {
    fixture.state = { done: false, last_step: "introduction" };
    fixture.tasks = [];
    claimVisitPrompt("tip.requests_after_empty_search");
    renderCard();
    expect(screen.queryByTestId("finish-setup-card")).not.toBeInTheDocument();
  });
});
