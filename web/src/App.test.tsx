import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { Profile, User } from "@/api/types";
import type { useAuth } from "@/hooks/useAuth";

type AuthState = ReturnType<typeof useAuth>;

let auth: Pick<AuthState, "user" | "profile">;

vi.mock("@/hooks/useAuth", async () => {
  const actual = await vi.importActual<typeof import("@/hooks/useAuth")>("@/hooks/useAuth");
  return { ...actual, useAuth: () => auth as AuthState };
});

vi.mock("@/player/bandwidth-probe", () => ({
  scheduleBandwidthProbe: () => () => {},
}));

const engineProbeMocks = vi.hoisted(() => ({
  enabled: true,
  probeEngineCapabilities: vi.fn(async () => null),
  probeExtendedOutput: vi.fn(async () => true),
}));

vi.mock("@/player/engine/settings", () => ({
  isBrowserDecodingEnabled: () => engineProbeMocks.enabled,
}));

vi.mock("@/player/engine/capabilities", () => ({
  probeEngineCapabilities: engineProbeMocks.probeEngineCapabilities,
  probeExtendedOutput: engineProbeMocks.probeExtendedOutput,
}));

vi.mock("@/player/hooks/useCodecDetection", () => ({
  prewarmCodecDetection: vi.fn(),
}));

vi.mock("@/player/diskBuffer/segmentStore", () => ({
  deleteAbandonedStores: vi.fn(async () => undefined),
}));

import { PlaybackCapabilityPrewarmer, QueryCacheManager } from "@/App";

function makeUser(id: number): User {
  return {
    id,
    username: `user-${id}`,
    email: "",
    role: "user",
    permissions: [],
    download_allowed: false,
  };
}

function makeProfile(id: string): Profile {
  return { id, name: id } as Profile;
}

function renderManager() {
  const queryClient = new QueryClient();
  const clear = vi.spyOn(queryClient, "clear");
  const view = render(
    <QueryClientProvider client={queryClient}>
      <QueryCacheManager />
    </QueryClientProvider>,
  );
  const signIn = (next: Pick<AuthState, "user" | "profile">) => {
    auth = next;
    view.rerender(
      <QueryClientProvider client={queryClient}>
        <QueryCacheManager />
      </QueryClientProvider>,
    );
  };
  return { clear, signIn };
}

describe("QueryCacheManager", () => {
  beforeEach(() => {
    auth = { user: null, profile: null };
  });

  it("clears the cache on sign-out", () => {
    const { clear, signIn } = renderManager();
    signIn({ user: makeUser(1), profile: makeProfile("p-1") });

    signIn({ user: null, profile: null });

    expect(clear).toHaveBeenCalledTimes(1);
  });
});

describe("PlaybackCapabilityPrewarmer", () => {
  beforeEach(() => {
    auth = { user: makeUser(1), profile: makeProfile("p-1") };
    engineProbeMocks.enabled = true;
    engineProbeMocks.probeEngineCapabilities.mockClear();
    engineProbeMocks.probeExtendedOutput.mockClear();
    vi.stubGlobal("requestIdleCallback", (cb: () => void) => {
      cb();
      return 1;
    });
    vi.stubGlobal("cancelIdleCallback", vi.fn());
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("prewarms probeExtendedOutput on HDR displays when browser decoding is enabled", async () => {
    vi.stubGlobal(
      "matchMedia",
      vi.fn((query: string) => ({ matches: query === "(dynamic-range: high)" })),
    );
    render(<PlaybackCapabilityPrewarmer />);

    await waitFor(() => expect(engineProbeMocks.probeEngineCapabilities).toHaveBeenCalledOnce());
    expect(engineProbeMocks.probeExtendedOutput).toHaveBeenCalledOnce();
  });

  it("skips probeExtendedOutput on SDR displays", async () => {
    vi.stubGlobal(
      "matchMedia",
      vi.fn(() => ({ matches: false })),
    );
    render(<PlaybackCapabilityPrewarmer />);

    await waitFor(() => expect(engineProbeMocks.probeEngineCapabilities).toHaveBeenCalledOnce());
    expect(engineProbeMocks.probeExtendedOutput).not.toHaveBeenCalled();
  });
});
