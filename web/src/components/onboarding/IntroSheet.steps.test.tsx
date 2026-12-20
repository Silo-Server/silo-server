import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { OnboardingStep } from "@/api/v2/onboarding";
import { IntroSheet } from "./IntroSheet";
import { introSteps } from "./introSteps";
import type { WatchHistoryStepProps } from "./IntroWatchHistoryStep";

// The three-step introduction (C2): playback settings, watch history,
// favorites, each with Not now and Start watching.

const calls = vi.hoisted(() => ({
  progress: vi.fn(),
  task: vi.fn(),
  setting: vi.fn(),
  order: [] as string[],
  authorityActive: true,
}));

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ profile: { id: "p1", name: "Alex" }, selectProfile: vi.fn() }),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => ({ profileId: "p1", accessToken: "a", profileToken: null }),
  isCapturedProfileAuthorityActive: () => calls.authorityActive,
}));
vi.mock("@/hooks/useBranding", () => ({ useBranding: () => ({ serverName: "Den" }) }));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingProgress: () => ({ mutateAsync: calls.progress }),
  useWriteOnboardingTask: () => ({ mutateAsync: calls.task }),
}));
vi.mock("@/hooks/queries/settingValues", () => ({
  useSetSettingValue: () => ({ mutateAsync: calls.setting }),
  useEffectiveSettings: () => ({
    isSuccess: true,
    data: { "playback.subtitle_language": { value: "en" } },
  }),
}));
// History import fills step 2 later; here it is a stand-in that uses the seam.
vi.mock("./IntroWatchHistoryStep", () => ({
  WATCH_HISTORY_STEP_TITLE: null,
  WatchHistoryStep: ({ route, primaryRef, onLeaveForImport }: WatchHistoryStepProps) => (
    <button type="button" ref={primaryRef} onClick={() => onLeaveForImport(route ?? "/")}>
      Connect a service
    </button>
  ),
}));

const base: OnboardingStep = {
  id: "introduction",
  kind: "sheet",
  welcome_message: "",
  require_ack: false,
  actions: [],
  settings: [
    {
      target: "setting",
      key: "playback.subtitle_mode",
      control: "select",
      default: "auto",
      value: "auto",
      options: [
        { value: "auto", label: "Only for foreign audio" },
        { value: "always", label: "Always on" },
        { value: "off", label: "Off unless I turn them on" },
      ],
    },
  ],
};
const favorites = { id: "favorites", route: "/taste-seed" };
const history = { id: "watch_history", route: "/settings/history-import" };
const withActions = (...actions: { id: string; route?: string }[]) => ({ ...base, actions });

function renderSheet(
  sheet: OnboardingStep,
  mode: "first" | "resume" | "replay" = "first",
  closedSteps?: string[],
) {
  const onClose = vi.fn();
  const view = (suspended = false) => (
    <MemoryRouter initialEntries={["/"]}>
      <Routes>
        <Route
          path="/"
          element={
            <IntroSheet
              tourId="core-2026-07"
              sheet={sheet}
              mode={mode}
              tasks
              onClose={onClose}
              suspended={suspended}
              closedSteps={closedSteps}
            />
          }
        />
        <Route path="/taste-seed" element={<p>Favorites picker</p>} />
        <Route path="/settings/history-import" element={<p>History import</p>} />
      </Routes>
    </MemoryRouter>
  );
  const result = render(view());
  return { onClose, rerender: (suspended: boolean) => result.rerender(view(suspended)) };
}

const click = (name: string) => fireEvent.click(screen.getByRole("button", { name }));

/** Waits for a step to show and for its click guard (two frames) to pass. */
async function reach(count: string) {
  await screen.findByText(count);
  await act(() => new Promise((resolve) => setTimeout(resolve, 80)));
}

beforeEach(() => {
  calls.order = [];
  calls.authorityActive = true;
  calls.task.mockImplementation(({ id, state }: { id: string; state: string }) => {
    calls.order.push(`${id}:${state}`);
    return Promise.resolve({});
  });
  calls.progress.mockImplementation((body: { completed?: boolean; skipped?: boolean }) => {
    calls.order.push(body.completed ? "complete" : body.skipped ? "skip" : "progress");
    return Promise.resolve({ done: true });
  });
  calls.setting.mockImplementation(({ key }: { key: string }) => {
    calls.order.push(key);
    return Promise.resolve({});
  });
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it("orders the steps as C2 sets and leaves out what isn't offered", () => {
  expect(introSteps(withActions(favorites, history))).toEqual([
    "playback_preferences",
    "watch_history",
    "favorites",
  ]);
  expect(introSteps(withActions(favorites))).toEqual(["playback_preferences", "favorites"]);
  expect(introSteps(base)).toEqual(["playback_preferences"]);

  renderSheet(base);
  // One step: no count and no Next, Start watching is the main button.
  expect(screen.queryByText(/^Step /)).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Next" })).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Start watching" })).toHaveFocus();
});

// Next runs the same revision check Start watching does (progress, with the
// state's validator) before any choice is saved, without finishing.
it("saves the choices on Next after the revision check, then shows the next step", async () => {
  renderSheet(withActions(favorites));
  expect(screen.getByRole("dialog", { name: "Welcome to Den, Alex" })).toHaveAccessibleDescription(
    "Step 1 of 2",
  );
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  click("Next");
  expect(await screen.findByRole("dialog", { name: "Pick a few favorites" })).toBeInTheDocument();
  expect(calls.order).toEqual([
    "progress",
    "playback_preferences:deferred",
    "progress",
    "playback.subtitle_mode",
    "playback_preferences:answered",
  ]);
});

it("saves nothing on Next when the introduction finished elsewhere", async () => {
  const { onClose } = renderSheet(withActions(favorites), "resume");
  calls.progress.mockRejectedValueOnce(Object.assign(new Error("stale"), { status: 412 }));
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  click("Next");
  expect(await screen.findByRole("alert")).toBeInTheDocument();
  expect(calls.setting).not.toHaveBeenCalled();
  expect(calls.order).not.toContain("playback_preferences:answered");
  expect(onClose).not.toHaveBeenCalled();
});

it("announces a new step and moves focus to its main button", async () => {
  renderSheet(withActions(favorites));
  click("Next");
  await reach("Step 2 of 2");
  expect(screen.getByRole("button", { name: "Pick favorites" })).toHaveFocus();
  expect(document.querySelector("[aria-live='polite']")).toHaveTextContent(
    "Step 2 of 2 Pick a few favorites",
  );
});

it("dismisses the playback step on Not now and saves nothing", async () => {
  renderSheet(withActions(history, favorites));
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  click("Not now");
  await reach("Step 2 of 3");
  click("Not now");
  await reach("Step 3 of 3");
  expect(calls.order).toEqual([
    "progress",
    "playback_preferences:dismissed",
    "watch_history:dismissed",
  ]);
  expect(calls.setting).not.toHaveBeenCalled();
});

it("moves on from Not now when the dismissed write fails", async () => {
  calls.task.mockRejectedValue(new Error("offline"));
  const { onClose } = renderSheet(withActions(favorites));
  click("Not now");
  await reach("Step 2 of 2");
  click("Not now");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("ends the introduction on Not now at the last step", async () => {
  const { onClose } = renderSheet(withActions(favorites));
  click("Next");
  await reach("Step 2 of 2");
  click("Not now");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toEqual([
    "progress",
    "progress",
    "playback_preferences:answered",
    "favorites:dismissed",
    "complete",
  ]);
  expect(screen.queryByText("Favorites picker")).not.toBeInTheDocument();
});

it("ends a one-step introduction on Not now without saving the choices", async () => {
  const { onClose } = renderSheet(base);
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  click("Not now");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toEqual(["progress", "playback_preferences:dismissed", "complete"]);
  expect(calls.setting).not.toHaveBeenCalled();
});

// A quick double click finishes its first press before the second lands:
// the second (detail 2) must not act on the next step's button, which may
// sit where the first one was.
it("ignores the second click of a double click on Next", async () => {
  renderSheet(withActions(favorites));
  fireEvent.click(screen.getByRole("button", { name: "Next" }), { detail: 1 });
  await screen.findByText("Step 2 of 2");
  fireEvent.click(screen.getByRole("button", { name: "Pick favorites" }), { detail: 2 });
  await reach("Step 2 of 2");
  expect(calls.order).not.toContain("complete");
  expect(screen.queryByText("Favorites picker")).not.toBeInTheDocument();
});

it("ignores the second click of a double click on Not now", async () => {
  renderSheet(withActions(history, favorites));
  fireEvent.click(screen.getByRole("button", { name: "Not now" }), { detail: 1 });
  await screen.findByText("Step 2 of 3");
  fireEvent.click(screen.getByRole("button", { name: "Not now" }), { detail: 2 });
  await reach("Step 2 of 3");
  expect(calls.order).toEqual(["progress", "playback_preferences:dismissed"]);
});

// A press while the step has just appeared (a key held down, a tap that
// bounces) waits for the step to settle.
it("ignores a press on a step that has just appeared", async () => {
  const frames: FrameRequestCallback[] = [];
  const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation((cb) => {
    frames.push(cb);
    return frames.length;
  });
  renderSheet(withActions(history, favorites));
  click("Not now");
  await screen.findByText("Step 2 of 3");
  click("Not now");
  // Let any write the press started run before checking.
  await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
  expect(calls.order).not.toContain("watch_history:dismissed");
  expect(screen.getByText("Step 2 of 3")).toBeInTheDocument();
  // Two frames later the step takes presses.
  act(() => {
    while (frames.length) frames.shift()!(0);
  });
  click("Not now");
  await screen.findByText("Step 3 of 3");
  expect(calls.order).toContain("watch_history:dismissed");
  raf.mockRestore();
});

it("finishes from the first step with its choices and asks nothing of the rest", async () => {
  const { onClose } = renderSheet(withActions(history, favorites));
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  click("Start watching");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toEqual([
    "progress",
    "playback_preferences:deferred",
    "complete",
    "playback.subtitle_mode",
    "playback_preferences:answered",
  ]);
});

it("finishes from a later step with progress alone", async () => {
  const { onClose } = renderSheet(withActions(history, favorites));
  click("Next");
  await reach("Step 2 of 3");
  click("Start watching");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  // Steps 2 and 3 were never answered: Getting started still offers them.
  expect(calls.order).toEqual([
    "progress",
    "progress",
    "playback_preferences:answered",
    "complete",
  ]);
});

it("finishes, then opens the favorites picker", async () => {
  const { onClose } = renderSheet(withActions(favorites));
  click("Next");
  await reach("Step 2 of 2");
  click("Pick favorites");
  expect(await screen.findByText("Favorites picker")).toBeInTheDocument();
  expect(onClose).toHaveBeenCalled();
  // The picker records the favorites task when the person adds one.
  expect(calls.order).toEqual([
    "progress",
    "progress",
    "playback_preferences:answered",
    "complete",
  ]);
});

// History import records watch_history when an import actually starts, so
// leaving for it records nothing here.
it("leaves for the import from the watch history step without answering it", async () => {
  renderSheet(withActions(history, favorites));
  click("Next");
  await reach("Step 2 of 3");
  expect(screen.getByRole("button", { name: "Connect a service" })).toHaveFocus();
  click("Connect a service");
  expect(await screen.findByText("History import")).toBeInTheDocument();
  expect(calls.order).toEqual([
    "progress",
    "progress",
    "playback_preferences:answered",
    "complete",
  ]);
});

for (const [label, press] of [
  ["Not now", () => click("Not now")],
  ["Start watching", () => click("Start watching")],
  ["Pick favorites", () => click("Pick favorites")],
] as const) {
  it(`does nothing on ${label} once the session moved to another profile`, async () => {
    const { onClose } = renderSheet(withActions(favorites));
    click("Next");
    await reach("Step 2 of 2");
    calls.authorityActive = false;
    press();
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    expect(onClose).not.toHaveBeenCalled();
    expect(calls.order).not.toContain("complete");
    expect(screen.queryByText("Favorites picker")).not.toBeInTheDocument();
  });
}

it("keeps step 1 and owes the choices when a settings write on Next fails", async () => {
  calls.setting.mockRejectedValueOnce(new Error("offline"));
  renderSheet(withActions(favorites));
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  click("Next");
  expect(await screen.findByRole("alert")).toHaveTextContent("Your choices could not be saved.");
  expect(screen.getByText("Step 1 of 2")).toBeInTheDocument();
  expect(calls.order).toContain("playback_preferences:deferred");
  expect(calls.order).not.toContain("playback_preferences:answered");
});

// The server couldn't read the profile's settings and left them out: there
// is no playback step, and nothing is written for it.
it("leaves out the playback step when the server sends no settings", async () => {
  const { onClose } = renderSheet({ ...withActions(favorites), settings: undefined });
  expect(screen.getByRole("dialog", { name: "Pick a few favorites" })).toBeInTheDocument();
  expect(screen.queryByText(/^Step /)).not.toBeInTheDocument();
  click("Not now");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toEqual(["progress", "favorites:dismissed", "complete"]);
  expect(calls.setting).not.toHaveBeenCalled();
});

it("only finishes when the server offers no step at all", async () => {
  const { onClose } = renderSheet({ ...base, settings: undefined });
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  expect(calls.order).toContain("complete");
});

it("blocks Next when the first display couldn't be recorded", async () => {
  calls.progress.mockRejectedValueOnce(Object.assign(new Error("stale"), { status: 412 }));
  renderSheet(withActions(favorites));
  expect(await screen.findByRole("alert")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Next" })).toBeDisabled();
  click("Next");
  expect(calls.task).not.toHaveBeenCalled();
  expect(calls.setting).not.toHaveBeenCalled();
});

it("has no close control on any step when the welcome must be acknowledged", async () => {
  const { onClose } = renderSheet({ ...withActions(favorites), require_ack: true });
  expect(screen.queryByRole("button", { name: "Skip" })).not.toBeInTheDocument();
  fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
  expect(calls.order).not.toContain("skip");
  click("Next");
  await reach("Step 2 of 2");
  expect(screen.queryByRole("button", { name: "Skip" })).not.toBeInTheDocument();
  click("Not now");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toContain("complete");
});

it("resumes at the first step not yet answered or dismissed", async () => {
  renderSheet(withActions(history, favorites), "resume", ["playback_preferences", "watch_history"]);
  expect(screen.getByRole("dialog", { name: "Pick a few favorites" })).toHaveAccessibleDescription(
    "Step 3 of 3",
  );
});

it("only finishes when nothing is left to resume", async () => {
  const { onClose } = renderSheet(withActions(favorites), "resume", [
    "playback_preferences",
    "favorites",
  ]);
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  expect(calls.order).toEqual(["complete"]);
});

it("skips the whole introduction when closed on a later step", async () => {
  const { onClose } = renderSheet(withActions(favorites));
  click("Next");
  await reach("Step 2 of 2");
  click("Skip");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toEqual(["progress", "progress", "playback_preferences:answered", "skip"]);
});

it("keeps its step while playback hides it", async () => {
  const { rerender, onClose } = renderSheet(withActions(history, favorites), "resume");
  click("Next");
  await reach("Step 2 of 3");
  rerender(true);
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  rerender(false);
  expect(screen.getByText("Step 2 of 3")).toBeInTheDocument();
  expect(onClose).not.toHaveBeenCalled();
});

it("writes no progress from any step of a replay", async () => {
  const { onClose } = renderSheet(withActions(favorites), "replay");
  click("Next");
  await reach("Step 2 of 2");
  click("Not now");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.progress).not.toHaveBeenCalled();
  expect(calls.order).toEqual(["playback_preferences:answered", "favorites:dismissed"]);
});
