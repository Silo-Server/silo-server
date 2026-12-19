import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { OnboardingFlow } from "@/api/v2/onboarding";
import { useCompactIntroduction } from "./useCompactIntroduction";

const api = vi.hoisted(() => ({ read: vi.fn() }));
const context = { serverOrigin: "o", authContextVersion: 1, profileId: "p1", profileToken: null };

vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => context,
}));
vi.mock("@/api/v2/onboarding", async (original) => ({
  ...(await original<typeof import("@/api/v2/onboarding")>()),
  readCompactOnboardingFlow: api.read,
}));

const flowWith = (quality: string): OnboardingFlow =>
  ({
    version: 1,
    tour_id: "core-2026-07",
    steps: [
      {
        id: "introduction",
        kind: "sheet",
        settings: [
          {
            target: "setting",
            key: "playback.preferred_quality",
            control: "segmented",
            value: quality,
          },
        ],
      },
    ],
  }) as unknown as OnboardingFlow;

// Reopening after a save elsewhere shows the new choice, never the copy the
// first opening cached.
it("reads the sheet again on every opening", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  api.read.mockResolvedValueOnce(flowWith("auto"));
  const { result } = renderHook(() => useCompactIntroduction(), { wrapper });
  act(() => result.current.open());
  await vi.waitFor(() => expect(result.current.sheet?.settings?.[0]?.value).toBe("auto"));
  act(() => result.current.close());

  // Settings → Playback changes the quality; the next opening must show it.
  let answer: (flow: OnboardingFlow) => void = () => undefined;
  api.read.mockImplementationOnce(
    () => new Promise<OnboardingFlow>((resolve) => (answer = resolve)),
  );
  act(() => result.current.open());
  expect(result.current.sheet).toBeUndefined();
  expect(result.current.loading).toBe(true);
  await act(async () => answer(flowWith("1080p")));
  await vi.waitFor(() => expect(result.current.sheet?.settings?.[0]?.value).toBe("1080p"));
});
