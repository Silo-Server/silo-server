import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import GettingStartedSettings from "./GettingStartedSettings";

const fixture = vi.hoisted(() => ({
  capabilities: { compact_flow: true, tasks: true } as Record<string, boolean>,
  sheetProps: [] as { tasks: boolean }[],
  done: false,
  primary: true,
  actions: [] as { id: string; route?: string }[],
  capabilitiesFailed: false,
  stateFailed: false,
  refetchCapabilities: vi.fn(),
  refetchState: vi.fn(),
}));

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p1", is_primary: fixture.primary } }),
}));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => false }));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingCapabilities: () =>
    fixture.capabilitiesFailed
      ? { isPending: false, isError: true, refetch: fixture.refetchCapabilities }
      : { isPending: false, data: fixture.capabilities },
  useOnboardingState: () =>
    fixture.stateFailed
      ? { isError: true, refetch: fixture.refetchState }
      : { data: { tour_id: "core-2026-07", done: fixture.done } },
  useCompactOnboardingFlow: () => ({
    isSuccess: true,
    dataUpdatedAt: Number.MAX_SAFE_INTEGER,
    isFetching: false,
    refetch: vi.fn(),
    data: {
      version: 1,
      tour_id: "core-2026-07",
      steps: [{ id: "introduction", kind: "sheet", actions: fixture.actions }],
    },
  }),
}));
vi.mock("@/components/onboarding/IntroSheet", () => ({
  IntroSheet: ({ mode, tasks }: { mode: string; tasks: boolean }) => {
    fixture.sheetProps.push({ tasks });
    return <div role="dialog" aria-label={`sheet ${mode}`} />;
  },
}));

afterEach(() => {
  cleanup();
  fixture.done = false;
  fixture.primary = true;
  fixture.actions = [];
  fixture.capabilities = { compact_flow: true, tasks: true };
  fixture.capabilitiesFailed = false;
  fixture.stateFailed = false;
  fixture.sheetProps = [];
});

const renderPage = () =>
  render(
    <MemoryRouter initialEntries={["/settings/getting-started"]}>
      <Routes>
        <Route path="/settings/getting-started" element={<GettingStartedSettings />} />
        <Route path="/settings" element={<h1>Settings index</h1>} />
      </Routes>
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

it("returns to Settings on a server without the compact introduction", () => {
  fixture.capabilities = { compact_flow: false, tasks: false };
  renderPage();
  expect(screen.getByRole("heading", { name: "Settings index" })).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Resume introduction" })).not.toBeInTheDocument();
});

it("lets the sheet write tasks only when the server keeps them", () => {
  fixture.capabilities = { compact_flow: true, tasks: false };
  renderPage();
  fireEvent.click(screen.getByRole("button", { name: "Resume introduction" }));
  expect(fixture.sheetProps.at(-1)).toEqual({ tasks: false });
});

it("offers a retry instead of leaving when the capabilities can't be read", () => {
  fixture.capabilitiesFailed = true;
  renderPage();
  expect(screen.queryByRole("heading", { name: "Settings index" })).not.toBeInTheDocument();
  expect(screen.getByRole("alert")).toHaveTextContent("The introduction could not be loaded.");
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(fixture.refetchCapabilities).toHaveBeenCalled();
});

it("offers a retry when the introduction's state can't be read", () => {
  fixture.stateFailed = true;
  renderPage();
  expect(screen.getByRole("alert")).toHaveTextContent("The introduction could not be loaded.");
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(fixture.refetchState).toHaveBeenCalled();
});
