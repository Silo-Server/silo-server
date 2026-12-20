import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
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
}));

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ profile: { id: "p1", name: "Alex" }, selectProfile: vi.fn() }),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => ({ profileId: "p1", accessToken: "a", profileToken: null }),
  isCapturedProfileAuthorityActive: () => true,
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
  WatchHistoryStep: ({ route, onAnswered }: WatchHistoryStepProps) => (
    <button type="button" onClick={() => onAnswered({ leave: route })}>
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

function renderSheet(sheet: OnboardingStep, mode: "first" | "resume" | "replay" = "first") {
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

beforeEach(() => {
  calls.order = [];
  calls.task.mockImplementation(({ id, state }: { id: string; state: string }) => {
    calls.order.push(`${id}:${state}`);
    return Promise.resolve({});
  });
  calls.progress.mockImplementation((body: { completed?: boolean; skipped?: boolean }) => {
    calls.order.push(body.completed ? "complete" : body.skipped ? "skip" : "seen");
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

it("saves the choices on Next without finishing, then shows the next step", async () => {
  renderSheet(withActions(favorites));
  expect(screen.getByText("Step 1 of 2")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  click("Next");
  expect(await screen.findByRole("dialog", { name: "Pick a few favorites" })).toBeInTheDocument();
  expect(screen.getByText("Step 2 of 2")).toBeInTheDocument();
  expect(calls.order).toEqual([
    "seen",
    "playback_preferences:deferred",
    "playback.subtitle_mode",
    "playback_preferences:answered",
  ]);
});

it("dismisses the playback step on Not now and saves nothing", async () => {
  renderSheet(withActions(history, favorites));
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  click("Not now");
  expect(await screen.findByText("Step 2 of 3")).toBeInTheDocument();
  click("Not now");
  expect(await screen.findByText("Step 3 of 3")).toBeInTheDocument();
  expect(calls.order).toEqual([
    "seen",
    "playback_preferences:dismissed",
    "watch_history:dismissed",
  ]);
  expect(calls.setting).not.toHaveBeenCalled();
});

it("ends the introduction on Not now at the last step", async () => {
  const { onClose } = renderSheet(withActions(favorites));
  click("Next");
  await screen.findByText("Step 2 of 2");
  click("Not now");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toEqual([
    "seen",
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
  expect(calls.order).toEqual(["seen", "playback_preferences:dismissed", "complete"]);
  expect(calls.setting).not.toHaveBeenCalled();
});

it("finishes from the first step with its choices and asks nothing of the rest", async () => {
  const { onClose } = renderSheet(withActions(history, favorites));
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  click("Start watching");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toEqual([
    "seen",
    "playback_preferences:deferred",
    "complete",
    "playback.subtitle_mode",
    "playback_preferences:answered",
  ]);
});

it("finishes from a later step with progress alone", async () => {
  const { onClose } = renderSheet(withActions(history, favorites));
  click("Next");
  await screen.findByText("Step 2 of 3");
  click("Start watching");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  // Steps 2 and 3 were never answered: Getting started still offers them.
  expect(calls.order).toEqual(["seen", "playback_preferences:answered", "complete"]);
});

it("finishes, then opens the favorites picker", async () => {
  const { onClose } = renderSheet(withActions(favorites));
  click("Next");
  await screen.findByText("Step 2 of 2");
  click("Pick favorites");
  expect(await screen.findByText("Favorites picker")).toBeInTheDocument();
  expect(onClose).toHaveBeenCalled();
  // The picker records the favorites task when the person adds one.
  expect(calls.order).toEqual(["seen", "playback_preferences:answered", "complete"]);
});

it("answers watch history through its step and can leave for its screen", async () => {
  renderSheet(withActions(history, favorites));
  click("Next");
  await screen.findByRole("button", { name: "Connect a service" });
  click("Connect a service");
  expect(await screen.findByText("History import")).toBeInTheDocument();
  expect(calls.order).toEqual([
    "seen",
    "playback_preferences:answered",
    "watch_history:answered",
    "complete",
  ]);
});

it("skips the whole introduction when closed on a later step", async () => {
  const { onClose } = renderSheet(withActions(favorites));
  click("Next");
  await screen.findByText("Step 2 of 2");
  click("Skip");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toEqual(["seen", "playback_preferences:answered", "skip"]);
});

it("keeps its step while playback hides it", async () => {
  const { rerender, onClose } = renderSheet(withActions(history, favorites), "resume");
  click("Next");
  await screen.findByText("Step 2 of 3");
  rerender(true);
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  rerender(false);
  expect(screen.getByText("Step 2 of 3")).toBeInTheDocument();
  expect(onClose).not.toHaveBeenCalled();
});

it("writes no progress from any step of a replay", async () => {
  const { onClose } = renderSheet(withActions(favorites), "replay");
  click("Next");
  await screen.findByText("Step 2 of 2");
  click("Not now");
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.progress).not.toHaveBeenCalled();
  expect(calls.order).toEqual(["playback_preferences:answered", "favorites:dismissed"]);
});
