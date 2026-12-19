import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { OnboardingStep } from "@/api/v2/onboarding";
import { IntroSheet } from "./IntroSheet";

const calls = vi.hoisted(() => ({
  progress: vi.fn(),
  task: vi.fn(),
  update: vi.fn(),
}));

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ profile: { id: "p1", name: "Alex" }, selectProfile: vi.fn() }),
}));
vi.mock("@/hooks/useBranding", () => ({ useBranding: () => ({ serverName: "Den" }) }));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingProgress: () => ({ mutateAsync: calls.progress }),
  useWriteOnboardingTask: () => ({ mutate: calls.task }),
}));
vi.mock("@/hooks/queries/profiles", () => ({
  useUpdateProfile: () => ({ mutateAsync: calls.update }),
}));
vi.mock("./profileFieldSync", () => ({ useProfileFieldSync: () => () => () => undefined }));

const sheet: OnboardingStep = {
  id: "introduction",
  kind: "sheet",
  welcome_message: "",
  require_ack: false,
  actions: [],
  settings: [
    {
      target: "profile_field",
      key: "quality_preference",
      control: "segmented",
      default: "auto",
      value: "auto",
      options: [
        { value: "auto", label: "Auto" },
        { value: "1080p", label: "1080p" },
        { value: "4k", label: "4K" },
      ],
    },
    {
      target: "profile_field",
      key: "subtitle_mode",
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

function renderSheet(mode: "first" | "resume" | "replay", step: OnboardingStep = sheet) {
  const onClose = vi.fn();
  render(
    <MemoryRouter>
      <IntroSheet tourId="core-2026-07" sheet={step} mode={mode} onClose={onClose} />
    </MemoryRouter>,
  );
  return onClose;
}

beforeEach(() => {
  calls.progress.mockResolvedValue({ done: true });
  calls.update.mockImplementation(({ id, body }) => Promise.resolve({ id, ...body }));
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it("greets the profile and saves its choices on Start watching", async () => {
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
  expect(calls.update).toHaveBeenCalledWith({
    id: "p1",
    body: { quality_preference: "4k", subtitle_mode: "always" },
  });
  expect(calls.progress).toHaveBeenLastCalledWith({
    tour_id: "core-2026-07",
    last_step: "introduction",
    completed: true,
  });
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
  expect(calls.update).not.toHaveBeenCalled();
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
  expect(calls.update).not.toHaveBeenCalled();
  expect(calls.task).toHaveBeenCalledWith({ id: "playback_preferences", state: "answered" });
});

it("offers no Skip when the welcome must be acknowledged", () => {
  renderSheet("first", { ...sheet, require_ack: true, welcome_message: "House rules apply." });
  expect(screen.getByText("House rules apply.")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Skip" })).not.toBeInTheDocument();
});
