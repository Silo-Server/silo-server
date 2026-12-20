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
  subtitleLanguage: "en" as string | null,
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
  useEffectiveSettings: () => ({
    isSuccess: true,
    data: { "playback.subtitle_language": { value: calls.subtitleLanguage } },
  }),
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
      key: "playback.preferred_quality",
      control: "segmented",
      default: "auto",
      value: "auto",
      options: [
        { value: "auto", label: "Auto" },
        { value: "720p", label: "720p" },
        { value: "1080p", label: "1080p" },
        { value: "2160p", label: "4K" },
      ],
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
  calls.subtitleLanguage = "en";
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

  fireEvent.click(screen.getByRole("button", { name: "4K" }));
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));

  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.setting).toHaveBeenCalledWith({
    key: "playback.preferred_quality",
    value: "2160p",
    identity: { scope: "profile" },
    profileContext: snapshot,
  });
  expect(calls.setting).toHaveBeenCalledWith({
    key: "playback.subtitle_mode",
    value: "always",
    identity: { scope: "profile" },
    profileContext: snapshot,
  });
  // Nothing else, such as the bitrate, is written.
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
    "playback.preferred_quality",
    "playback.subtitle_mode",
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
  expect(screen.getByRole("button", { name: "4K" })).toBeDisabled();
});

it("points to Language & Subtitles when the profile has no subtitle language", () => {
  calls.subtitleLanguage = null;
  renderSheet("resume");
  expect(screen.getByRole("link", { name: "Language & Subtitles" })).toHaveAttribute(
    "href",
    "/settings/subtitle-appearance",
  );
  fireEvent.click(screen.getByRole("radio", { name: "Off unless I turn them on" }));
  expect(screen.queryByRole("link", { name: "Language & Subtitles" })).not.toBeInTheDocument();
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
  fireEvent.click(screen.getByRole("button", { name: "4K" }));
  fireEvent.click(screen.getByRole("radio", { name: "Always on" }));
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

// An administrator's limit caps the profile below its stored 4K: the sheet
// shows the stored choice, higher options can't be picked, and keeping the
// stored choice writes nothing.
it("shows a capped quality as stored and keeps it without a write", async () => {
  const capped = {
    ...sheet,
    settings: sheet.settings!.map((spec, i) =>
      i === 0 ? { ...spec, value: "2160p", max: "1080p" } : spec,
    ),
  };
  const onClose = renderSheet("resume", capped);
  expect(screen.getByText("This profile can play up to 1080p.")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "4K" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "4K" })).toHaveAttribute("aria-pressed", "true");
  expect(screen.getByRole("button", { name: "1080p" })).toBeEnabled();
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));
  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.setting).not.toHaveBeenCalled();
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

// With both choices at the values read there is nothing to save, so a task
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
