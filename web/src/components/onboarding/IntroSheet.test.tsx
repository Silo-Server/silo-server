import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { OnboardingStep } from "@/api/v2/onboarding";
import { IntroSheet } from "./IntroSheet";

const calls = vi.hoisted(() => ({
  progress: vi.fn(),
  task: vi.fn(),
  setting: vi.fn(),
  order: [] as string[],
  authorityActive: true,
}));
const snapshot = vi.hoisted(() => ({ profileId: "p1", accessToken: "a", profileToken: null }));

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ profile: { id: "p1", name: "Alex" }, selectProfile: vi.fn() }),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => snapshot,
  isCapturedProfileAuthorityActive: () => calls.authorityActive,
}));
vi.mock("@/hooks/useBranding", () => ({ useBranding: () => ({ serverName: "Den" }) }));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingProgress: () => ({ mutateAsync: calls.progress }),
  useWriteOnboardingTask: () => ({ mutateAsync: calls.task }),
}));
vi.mock("@/hooks/queries/settingValues", () => ({
  useSetSettingValue: () => ({ mutateAsync: calls.setting }),
}));

const sheet: OnboardingStep = {
  id: "introduction",
  kind: "sheet",
  welcome_message: "",
  require_ack: false,
  actions: [],
  settings: [
    {
      target: "setting",
      key: "playback.audio_language",
      control: "language",
      option_set: "playback_audio_languages",
      unset_label: "Original language",
    },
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
    {
      target: "setting",
      key: "playback.subtitle_language",
      control: "language",
      option_set: "playback_subtitle_languages",
      unset_label: "None",
      value: "en",
    },
    {
      target: "setting",
      key: "playback.intro_skip_mode",
      control: "toggle",
      label: "Skip intros",
      default: "ask",
      value: "ask",
      options: [
        { value: "ask", label: "Ask to skip" },
        { value: "always", label: "Skip automatically" },
      ],
    },
    {
      target: "setting",
      key: "playback.auto_skip_recap",
      control: "toggle",
      label: "Skip recaps",
      default: "false",
      value: "false",
      options: [
        { value: "false", label: "Off" },
        { value: "true", label: "On" },
      ],
    },
  ],
};

function renderSheet(
  mode: "first" | "resume" | "replay",
  step: OnboardingStep = sheet,
  tasks = true,
) {
  const onClose = vi.fn();
  render(
    <MemoryRouter>
      <IntroSheet tourId="core-2026-07" sheet={step} mode={mode} tasks={tasks} onClose={onClose} />
    </MemoryRouter>,
  );
  return onClose;
}

beforeEach(() => {
  calls.order = [];
  calls.authorityActive = true;
  calls.task.mockImplementation(({ state }: { state: string }) => {
    calls.order.push(`task:${state}`);
    return Promise.resolve({});
  });
  calls.progress.mockImplementation((body: { completed?: boolean }) => {
    calls.order.push(body.completed ? "complete" : "progress");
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

it("greets the profile, finishes, then saves its choices to the settings playback reads", async () => {
  const onClose = renderSheet("first");
  expect(screen.getByRole("dialog", { name: "Welcome to Den, Alex" })).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Pick favorites" })).not.toBeInTheDocument();
  // Showing the sheet records it as seen, so leaving now reads as interrupted.
  await waitFor(() =>
    expect(calls.progress).toHaveBeenCalledWith({
      tour_id: "core-2026-07",
      last_step: "introduction",
    }),
  );

  // How you watch: languages, subtitles and skips, and never quality.
  expect(screen.getByRole("heading", { name: "How you watch" })).toBeInTheDocument();
  expect(screen.getByLabelText("Audio language")).toHaveTextContent("Original language");
  expect(screen.getByLabelText("Subtitle language")).toHaveTextContent("English");
  expect(screen.queryByText(/quality/i)).not.toBeInTheDocument();

  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  fireEvent.click(screen.getByRole("switch", { name: "Skip recaps automatically" }));
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));

  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.setting).toHaveBeenCalledWith({
    key: "playback.subtitle_mode",
    value: "always",
    identity: { scope: "profile" },
    profileContext: snapshot,
  });
  expect(calls.setting).toHaveBeenCalledWith({
    key: "playback.auto_skip_recap",
    value: true,
    identity: { scope: "profile" },
    profileContext: snapshot,
  });
  // Only the choices that changed are written.
  expect(calls.setting).toHaveBeenCalledTimes(2);
  expect(calls.progress).toHaveBeenLastCalledWith({
    tour_id: "core-2026-07",
    last_step: "introduction",
    completed: true,
  });
  // The choices are first marked owed, then progress finishes before any
  // choice is saved (a refused write saves nothing), and the answer is last.
  expect(calls.order).toEqual([
    "progress",
    "task:deferred",
    "complete",
    "playback.subtitle_mode",
    "playback.auto_skip_recap",
    "task:answered",
  ]);
});

for (const [step, fail] of [
  ["a choice", "setting"],
  ["the answer", "task:answered"],
] as const) {
  it(`leaves the choices owed when saving ${step} fails`, async () => {
    if (fail === "setting") calls.setting.mockRejectedValueOnce(new Error("offline"));
    else {
      calls.task.mockImplementation(({ state }: { state: string }) => {
        calls.order.push(`task:${state}`);
        return state === "answered" ? Promise.reject(new Error("offline")) : Promise.resolve({});
      });
    }
    const onClose = renderSheet("first");
    fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
    fireEvent.click(screen.getByRole("button", { name: "Start watching" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Your choices could not be saved.");
    expect(onClose).not.toHaveBeenCalled();
    // Deferred went out before the introduction finished, so Home offers
    // "Finish setting up" next time even though progress is complete.
    expect(calls.order.indexOf("task:deferred")).toBeLessThan(calls.order.indexOf("complete"));
    expect(calls.order).not.toContain(fail === "setting" ? "task:answered" : "done");
  });
}

it("locks the choices while saving and after a failure", async () => {
  calls.setting.mockRejectedValueOnce(new Error("offline"));
  renderSheet("resume");
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));
  await screen.findByRole("alert");
  expect(screen.getByRole("radio", { name: "Off unless I turn them on" })).toBeDisabled();
  expect(screen.getByRole("switch", { name: "Skip intros automatically" })).toBeDisabled();
});

it("asks for a subtitle language only while subtitles can show", () => {
  renderSheet("resume");
  expect(screen.getByLabelText("Subtitle language")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("radio", { name: "Off unless I turn them on" }));
  expect(screen.queryByLabelText("Subtitle language")).not.toBeInTheDocument();
});

it("does nothing more once the session moved to another profile", async () => {
  calls.task.mockImplementation(({ state }: { state: string }) => {
    calls.order.push(`task:${state}`);
    if (state === "answered") calls.authorityActive = false;
    return Promise.resolve({});
  });
  const onClose = renderSheet("resume", { ...sheet, actions: [{ id: "favorites" }] });
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  expect(await screen.findByRole("alert")).toBeInTheDocument();
  expect(onClose).not.toHaveBeenCalled();
});

it("saves nothing on Skip", async () => {
  const onClose = renderSheet("first");
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  fireEvent.click(screen.getByRole("button", { name: "Skip" }));

  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.progress).toHaveBeenLastCalledWith({
    tour_id: "core-2026-07",
    last_step: "introduction",
    skipped: true,
  });
  expect(calls.setting).not.toHaveBeenCalled();
  expect(calls.task).not.toHaveBeenCalled();
});

it("shows a refused first write at once and saves nothing after it", async () => {
  calls.progress.mockRejectedValueOnce(Object.assign(new Error("stale"), { status: 412 }));
  renderSheet("first");
  expect(await screen.findByRole("alert")).toHaveTextContent("Your choices could not be saved.");
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  expect(screen.getByRole("button", { name: "Start watching" })).toBeDisabled();
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));
  expect(calls.progress).toHaveBeenCalledTimes(1);
  expect(calls.setting).not.toHaveBeenCalled();
});

it("stops when the profile changes between two writes", async () => {
  calls.setting.mockImplementationOnce(({ key }: { key: string }) => {
    calls.order.push(key);
    // Another profile is picked while the first write is on its way.
    calls.authorityActive = false;
    return Promise.resolve({});
  });
  const onClose = renderSheet("resume");
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  fireEvent.click(screen.getByRole("switch", { name: "Skip intros automatically" }));
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));
  expect(await screen.findByRole("alert")).toBeInTheDocument();
  expect(calls.setting).toHaveBeenCalledTimes(1);
  // The choices stay owed: deferred went out, the answer never does.
  expect(calls.order).toContain("task:deferred");
  expect(calls.order).not.toContain("task:answered");
  expect(onClose).not.toHaveBeenCalled();
});

it("leaves tasks alone on a server that doesn't keep them", async () => {
  const onClose = renderSheet("resume", sheet, false);
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.task).not.toHaveBeenCalled();
});

it("replays without touching progress and offers favorites when the server does", async () => {
  const onClose = renderSheet("replay", {
    ...sheet,
    actions: [{ id: "favorites", route: "/taste-seed" }],
  });
  expect(screen.getByText("Step 1 of 2")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));

  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.progress).not.toHaveBeenCalled();
  expect(calls.setting).not.toHaveBeenCalled();
  // Nothing to save: no choice is owed, so no deferred write.
  expect(calls.order).toEqual(["task:answered"]);
});

it("offers no Skip when the welcome must be acknowledged", () => {
  renderSheet("first", { ...sheet, require_ack: true, welcome_message: "House rules apply." });
  expect(screen.getByText("House rules apply.")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Skip" })).not.toBeInTheDocument();
});

it("hides while suspended and comes back with the choices made", () => {
  const onClose = vi.fn();
  const view = render(
    <MemoryRouter>
      <IntroSheet tourId="core-2026-07" sheet={sheet} mode="resume" tasks onClose={onClose} />
    </MemoryRouter>,
  );
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  const at = (suspended: boolean) =>
    view.rerender(
      <MemoryRouter>
        <IntroSheet
          tourId="core-2026-07"
          sheet={sheet}
          mode="resume"
          tasks
          onClose={onClose}
          suspended={suspended}
        />
      </MemoryRouter>,
    );
  at(true);
  expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  at(false);
  expect(screen.getByRole("radio", { name: "Always on" })).toBeChecked();
  // Hiding is not closing: nothing was skipped or saved.
  expect(onClose).not.toHaveBeenCalled();
  expect(calls.progress).not.toHaveBeenCalled();
});

// A profile that never wants the Skip Intro prompt ("never") sees the switch
// off. Turning it on and off again keeps "never" and writes nothing.
it("keeps an intro skip mode the switch doesn't name", async () => {
  const never = {
    ...sheet,
    settings: sheet.settings!.map((spec) =>
      spec.key === "playback.intro_skip_mode" ? { ...spec, value: "never" } : spec,
    ),
  };
  const onClose = renderSheet("resume", never);
  const skip = screen.getByRole("switch", { name: "Skip intros automatically" });
  expect(skip).not.toBeChecked();
  fireEvent.click(skip);
  expect(skip).toBeChecked();
  fireEvent.click(skip);
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.setting).not.toHaveBeenCalled();
});

// Without markers the server leaves the skips out, and so does the sheet.
it("shows no skip switches when the server offers none", () => {
  renderSheet("resume", {
    ...sheet,
    settings: sheet.settings!.filter((spec) => spec.control !== "toggle"),
  });
  expect(screen.queryByText("Skip intros and recaps")).not.toBeInTheDocument();
  expect(screen.queryByRole("switch")).not.toBeInTheDocument();
});

it("says when this device keeps its own setting", () => {
  renderSheet("resume", {
    ...sheet,
    settings: sheet.settings!.map((spec, i) =>
      i === 0 ? { ...spec, device_override: true } : spec,
    ),
  });
  const links = screen.getAllByRole("link", { name: "Your Devices" });
  expect(links).toHaveLength(1);
  expect(links[0]).toHaveAttribute("href", "/settings/devices");
});

// Playback began before the sheet could show: nobody has seen it, so it
// must not count as an interrupted introduction until it is visible.
it("records the first display only once the sheet is visible", () => {
  const at = (suspended: boolean) => (
    <MemoryRouter>
      <IntroSheet
        tourId="core-2026-07"
        sheet={sheet}
        mode="first"
        tasks
        onClose={vi.fn()}
        suspended={suspended}
      />
    </MemoryRouter>
  );
  const view = render(at(true));
  expect(calls.progress).not.toHaveBeenCalled();
  view.rerender(at(false));
  view.rerender(at(true));
  view.rerender(at(false));
  expect(calls.progress).toHaveBeenCalledTimes(1);
  expect(calls.progress).toHaveBeenCalledWith({
    tour_id: "core-2026-07",
    last_step: "introduction",
  });
});

// With every choice at the value read there is nothing to save, so a task
// write that fails can't hold up Start watching.
it("finishes without the task writes when nothing needs saving", async () => {
  calls.task.mockImplementation(({ state }: { state: string }) => {
    calls.order.push(`task:${state}`);
    return Promise.reject(new Error("offline"));
  });
  const onClose = renderSheet("first");
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.order).toEqual(["progress", "complete", "task:answered"]);
  expect(calls.setting).not.toHaveBeenCalled();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("stops before progress when the choices can't be marked owed", async () => {
  calls.task.mockImplementation(({ state }: { state: string }) => {
    calls.order.push(`task:${state}`);
    return Promise.reject(new Error("offline"));
  });
  const onClose = renderSheet("first");
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));
  expect(await screen.findByRole("alert")).toBeInTheDocument();
  expect(calls.order).toEqual(["progress", "task:deferred"]);
  expect(calls.setting).not.toHaveBeenCalled();
  expect(onClose).not.toHaveBeenCalled();
});
