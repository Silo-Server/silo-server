import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import PersonalizeSettings from "./PersonalizeSettings";

const fixture = vi.hoisted(() => ({
  compact: true as boolean | undefined,
  compactFlow: {} as Record<string, unknown>,
}));

vi.mock("@/hooks/queries/favorites", () => ({ useFavorites: () => ({ data: [] }) }));
vi.mock("@/hooks/queries/tasteSeed", () => ({ usePrefetchTasteSeedItems: () => undefined }));
vi.mock("@/components/settings/NotInterestedList", () => ({ NotInterestedList: () => null }));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingCapabilities: () =>
    fixture.compact === undefined
      ? { isPending: true }
      : { data: { compact_flow: fixture.compact, tasks: true } },
  useOnboardingState: () => ({ data: { tour_id: "core-2026-07", done: true } }),
  useOnboardingFlow: () => ({
    data: { tour_id: "core-2026-07", steps: [{ id: "welcome", kind: "welcome" }] },
  }),
  useCompactOnboardingFlow: () => fixture.compactFlow,
}));
vi.mock("@/components/onboarding/IntroSheet", () => ({
  IntroSheet: ({ mode }: { mode: string }) => <div role="dialog" aria-label={`sheet ${mode}`} />,
}));
vi.mock("@/components/onboarding/TourHost", () => ({
  TourHost: () => <div role="dialog" aria-label="tour" />,
}));

const loadedFlow = {
  isSuccess: true,
  dataUpdatedAt: Number.MAX_SAFE_INTEGER,
  isFetching: false,
  refetch: vi.fn(),
  data: { tour_id: "core-2026-07", steps: [{ id: "introduction", kind: "sheet" }] },
};

afterEach(() => {
  cleanup();
  fixture.compact = true;
  fixture.compactFlow = loadedFlow;
});
fixture.compactFlow = loadedFlow;

const replay = () => {
  render(
    <MemoryRouter>
      <PersonalizeSettings />
    </MemoryRouter>,
  );
  const name = fixture.compact ? "Show introduction again" : "Start the tour";
  fireEvent.click(screen.getByRole("button", { name }));
};

it("replays the compact introduction on a server that has it", () => {
  replay();
  expect(screen.getByRole("dialog", { name: "sheet replay" })).toBeInTheDocument();
  expect(screen.queryByRole("dialog", { name: "tour" })).not.toBeInTheDocument();
});

// A compact server's replay opens the stepped introduction, so it is
// described as the introduction, not the feature tour.
it("names the introduction on a server that has it", () => {
  render(
    <MemoryRouter>
      <PersonalizeSettings />
    </MemoryRouter>,
  );
  expect(screen.getByRole("heading", { name: "Introduction" })).toBeInTheDocument();
  expect(
    screen.getByText("A few quick steps: playback settings, your watch history and favorites."),
  ).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Start the tour" })).not.toBeInTheDocument();
});

it("keeps the multi-step tour on an older server", () => {
  fixture.compact = false;
  replay();
  expect(screen.getByRole("dialog", { name: "tour" })).toBeInTheDocument();
});

it("waits for the server's capabilities before offering a replay", () => {
  fixture.compact = undefined;
  render(
    <MemoryRouter>
      <PersonalizeSettings />
    </MemoryRouter>,
  );
  expect(screen.getByRole("button", { name: "Start the tour" })).toBeDisabled();
});

it("offers a retry when the introduction can't be read", () => {
  const refetch = vi.fn();
  fixture.compactFlow = { isFetching: false, isError: true, refetch };
  replay();
  expect(screen.getByRole("alert")).toHaveTextContent("The introduction could not be loaded.");
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(refetch).toHaveBeenCalled();
});
