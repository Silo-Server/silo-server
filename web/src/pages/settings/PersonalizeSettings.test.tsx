import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import PersonalizeSettings from "./PersonalizeSettings";

const fixture = vi.hoisted(() => ({ compact: true }));

vi.mock("@/hooks/queries/favorites", () => ({ useFavorites: () => ({ data: [] }) }));
vi.mock("@/hooks/queries/tasteSeed", () => ({ usePrefetchTasteSeedItems: () => undefined }));
vi.mock("@/components/settings/NotInterestedList", () => ({ NotInterestedList: () => null }));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingCapabilities: () => ({ data: { compact_flow: fixture.compact, tasks: true } }),
  useOnboardingState: () => ({ data: { tour_id: "core-2026-07", done: true } }),
  useOnboardingFlow: () => ({
    data: { tour_id: "core-2026-07", steps: [{ id: "welcome", kind: "welcome" }] },
  }),
  useCompactOnboardingFlow: () => ({
    data: { tour_id: "core-2026-07", steps: [{ id: "introduction", kind: "sheet" }] },
  }),
}));
vi.mock("@/components/onboarding/IntroSheet", () => ({
  IntroSheet: ({ mode }: { mode: string }) => <div role="dialog" aria-label={`sheet ${mode}`} />,
}));
vi.mock("@/components/onboarding/TourHost", () => ({
  TourHost: () => <div role="dialog" aria-label="tour" />,
}));

afterEach(() => {
  cleanup();
  fixture.compact = true;
});

const replay = () => {
  render(
    <MemoryRouter>
      <PersonalizeSettings />
    </MemoryRouter>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Start the tour" }));
};

it("replays the compact introduction on a server that has it", () => {
  replay();
  expect(screen.getByRole("dialog", { name: "sheet replay" })).toBeInTheDocument();
  expect(screen.queryByRole("dialog", { name: "tour" })).not.toBeInTheDocument();
});

it("keeps the multi-step tour on an older server", () => {
  fixture.compact = false;
  replay();
  expect(screen.getByRole("dialog", { name: "tour" })).toBeInTheDocument();
});
