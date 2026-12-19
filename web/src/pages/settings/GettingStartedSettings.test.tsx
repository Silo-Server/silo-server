import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import GettingStartedSettings from "./GettingStartedSettings";

const fixture = vi.hoisted(() => ({
  done: false,
  primary: true,
  actions: [] as { id: string; route?: string }[],
}));

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p1", is_primary: fixture.primary } }),
}));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => false }));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingState: () => ({ data: { tour_id: "core-2026-07", done: fixture.done } }),
  useCompactOnboardingFlow: () => ({
    data: {
      version: 1,
      tour_id: "core-2026-07",
      steps: [{ id: "introduction", kind: "sheet", actions: fixture.actions }],
    },
  }),
}));
vi.mock("@/components/onboarding/IntroSheet", () => ({
  IntroSheet: ({ mode }: { mode: string }) => <div role="dialog" aria-label={`sheet ${mode}`} />,
}));

afterEach(() => {
  cleanup();
  fixture.done = false;
  fixture.primary = true;
  fixture.actions = [];
});

const renderPage = () =>
  render(
    <MemoryRouter>
      <GettingStartedSettings />
    </MemoryRouter>,
  );

it("resumes an unfinished introduction and links the other first-run steps", () => {
  fixture.actions = [{ id: "favorites", route: "/taste-seed" }];
  renderPage();
  fireEvent.click(screen.getByRole("button", { name: "Resume introduction" }));
  expect(screen.getByRole("dialog", { name: "sheet resume" })).toBeInTheDocument();
  expect(screen.getByRole("link", { name: "Open playback settings" })).toHaveAttribute(
    "href",
    "/settings/playback",
  );
  expect(screen.getByRole("link", { name: "Pick favorites" })).toHaveAttribute(
    "href",
    "/taste-seed?from=settings",
  );
  expect(screen.getByRole("link", { name: "Open signed-in sessions" })).toHaveAttribute(
    "href",
    "/settings/sessions",
  );
});

it("replays a finished introduction and hides what the profile can't use", () => {
  fixture.done = true;
  fixture.primary = false;
  renderPage();
  fireEvent.click(screen.getByRole("button", { name: "Show introduction again" }));
  expect(screen.getByRole("dialog", { name: "sheet replay" })).toBeInTheDocument();
  expect(screen.queryByRole("link", { name: "Pick favorites" })).not.toBeInTheDocument();
  expect(screen.queryByRole("link", { name: "Open signed-in sessions" })).not.toBeInTheDocument();
});
