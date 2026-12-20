import { renderHook } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import {
  claimVisitPrompt,
  closeVisitPrompt,
  resetVisitPromptsForTest,
  useVisitPrompt,
} from "./onboardingPrompts";

vi.mock("@/pages/audiobooks/player/audiobookPlaybackContext", () => ({
  useAudiobookPlaybackController: () => null,
}));

beforeEach(() => resetVisitPromptsForTest());

// Switching profiles in the app starts that profile's own visit: the slot
// one profile's prompt took doesn't keep the next profile's introduction
// away, and each profile's visit is as it left it when it comes back.
it("keeps the visit's slot per profile", () => {
  expect(claimVisitPrompt("adult", "finish_setup")).toBe(true);

  const { result, rerender } = renderHook(
    ({ profile, id }: { profile: string; id: string }) => useVisitPrompt(profile, id, true),
    { initialProps: { profile: "kid", id: "introduction" } },
  );
  expect(result.current).toBe(true);

  // Back on the first profile, its card still holds its slot.
  rerender({ profile: "adult", id: "introduction" });
  expect(result.current).toBe(false);
  expect(claimVisitPrompt("adult", "finish_setup")).toBe(true);
});

it("shows a prompt to a new profile that another profile dismissed", () => {
  closeVisitPrompt("adult", "finish_setup");
  const { result } = renderHook(() => useVisitPrompt("kid", "finish_setup", true));
  expect(result.current).toBe(true);
});
