// @vitest-environment jsdom
import { act, cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { endContinueInAppOffer, offerContinueInApp } from "@/lib/continueInAppOffer";
import { OnboardingGate } from "./OnboardingGate";

vi.mock("./TourHost", () => ({ TourHost: () => <div role="dialog" aria-label="Tour" /> }));
vi.mock("@/lib/handheld", () => ({ isHandheldDevice: () => true }));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ profile: { id: "profile" }, user: { id: 7 } }),
}));
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingState: () => ({ data: { tour_id: "tour", done: false } }),
  useOnboardingFlow: () => ({
    data: { tour_id: "tour", steps: [{ id: "welcome", kind: "welcome", title: "Welcome" }] },
  }),
}));

beforeEach(() => sessionStorage.clear());
afterEach(cleanup);

function mount() {
  render(
    <MemoryRouter>
      <OnboardingGate>
        <h1>Home</h1>
      </OnboardingGate>
    </MemoryRouter>,
  );
}

// Right after sign-up on a phone, "Continue in the Silo App" opens first; two
// dialogs at once would hide it behind the tour.
it("holds the tour while Continue in the Silo App is offered, then starts it", async () => {
  offerContinueInApp(7);
  mount();
  // Long enough for the lazy tour to load if it were going to show.
  await act(() => new Promise((resolve) => setTimeout(resolve, 100)));
  expect(screen.queryByRole("dialog", { name: "Tour" })).toBeNull();

  act(() => endContinueInAppOffer());
  expect(await screen.findByRole("dialog", { name: "Tour" })).toBeTruthy();
});

it("starts the tour at once when nothing is offered", async () => {
  mount();
  expect(await screen.findByRole("dialog", { name: "Tour" })).toBeTruthy();
});
