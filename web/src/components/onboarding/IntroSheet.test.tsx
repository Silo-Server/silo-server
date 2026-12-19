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
  useWriteOnboardingTask: () => ({ mutate: calls.task }),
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
  // Progress is written before any choice, so a refused write saves nothing.
  expect(calls.order).toEqual([
    "progress",
    "complete",
    "playback.preferred_quality",
    "playback.subtitle_mode",
  ]);
  expect(calls.task).toHaveBeenCalledWith({ id: "playback_preferences", state: "answered" });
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
  expect(calls.task).not.toHaveBeenCalled();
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
  expect(screen.getByText("Favorites shape what Silo suggests.")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Start watching" }));

  await waitFor(() => expect(onClose).toHaveBeenCalled());
  expect(calls.progress).not.toHaveBeenCalled();
  expect(calls.setting).not.toHaveBeenCalled();
  expect(calls.task).toHaveBeenCalledWith({ id: "playback_preferences", state: "answered" });
});

it("offers no Skip when the welcome must be acknowledged", () => {
  renderSheet("first", { ...sheet, require_ack: true, welcome_message: "House rules apply." });
  expect(screen.getByText("House rules apply.")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Skip" })).not.toBeInTheDocument();
});
