import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { Profile, User } from "@/api/types";
import type { useAuth } from "@/hooks/useAuth";
import { profilePeekKey } from "@/lib/homeRows/peek";
import type { HomeRow } from "@/lib/homeRows/types";
import {
  markCriticalContentLoaded,
  resetCriticalContentLoadedForTests,
} from "@/lib/startupPriority";

type AuthState = ReturnType<typeof useAuth>;

let auth: Pick<AuthState, "user" | "profile">;

vi.mock("@/hooks/useAuth", async () => {
  const actual = await vi.importActual<typeof import("@/hooks/useAuth")>("@/hooks/useAuth");
  return { ...actual, useAuth: () => auth as AuthState };
});

const probe = vi.hoisted(() => ({ schedule: vi.fn(), stop: vi.fn() }));
vi.mock("@/player/bandwidth-probe", () => ({
  scheduleBandwidthProbe: () => {
    probe.schedule();
    return probe.stop;
  },
}));

const artworkCaps = vi.hoisted(() => ({
  stored: false,
  signals: [] as Array<AbortSignal | undefined>,
  load: vi.fn((signal?: AbortSignal) => {
    artworkCaps.signals.push(signal);
    artworkCaps.stored = true;
    return Promise.resolve();
  }),
}));
vi.mock("@/lib/artworkWidths", async () => {
  const actual = await vi.importActual<typeof import("@/lib/artworkWidths")>("@/lib/artworkWidths");
  return {
    ...actual,
    hasStoredImageCapabilities: () => artworkCaps.stored,
    loadImageCapabilities: (signal?: AbortSignal) => artworkCaps.load(signal),
  };
});

import { ArtworkCapabilityReader, BandwidthProbePrewarmer, QueryCacheManager } from "@/App";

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
  return { queryClient, clear, signIn };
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

  it("drops the last profile's Home rows poster peeks on a profile switch", () => {
    const { queryClient, signIn } = renderManager();
    signIn({ user: makeUser(1), profile: makeProfile("p-1") });
    const row = { id: "r1", sectionType: "continue_watching", config: {}, itemLimit: 20 };
    const key = profilePeekKey({ kind: "home" }, row as HomeRow);
    queryClient.setQueryData(key, [{ id: "movie-1", title: "Heat" }]);

    signIn({ user: makeUser(1), profile: makeProfile("p-2") });

    expect(queryClient.getQueryData(key)).toBeUndefined();
  });
});

describe("BandwidthProbePrewarmer", () => {
  beforeEach(() => {
    auth = { user: makeUser(1), profile: makeProfile("p-1") };
    probe.schedule.mockClear();
    probe.stop.mockClear();
  });

  it("defers bandwidth probing on non-playback routes until entering /watch", async () => {
    const view = render(
      <MemoryRouter initialEntries={["/"]}>
        <BandwidthProbePrewarmer />
      </MemoryRouter>,
    );
    await Promise.resolve();
    expect(probe.schedule).not.toHaveBeenCalled();

    view.unmount();
    const watchView = render(
      <MemoryRouter initialEntries={["/watch/movie-1"]}>
        <BandwidthProbePrewarmer />
      </MemoryRouter>,
    );
    await waitFor(() => expect(probe.schedule).toHaveBeenCalledTimes(1));
    watchView.unmount();
    expect(probe.stop).toHaveBeenCalledTimes(1);
  });
});

describe("ArtworkCapabilityReader", () => {
  beforeEach(() => {
    resetCriticalContentLoadedForTests();
    artworkCaps.stored = false;
    artworkCaps.signals.length = 0;
    artworkCaps.load.mockClear();
    auth = { user: makeUser(1), profile: makeProfile("p-1") };
  });

  afterEach(() => {
    resetCriticalContentLoadedForTests();
  });

  it("reads capabilities once on cold boot and does not re-fetch or abort when contentLoaded flips", async () => {
    const view = render(<ArtworkCapabilityReader />);
    await waitFor(() => expect(artworkCaps.load).toHaveBeenCalledTimes(1));
    expect(artworkCaps.stored).toBe(true);

    // Re-render while contentLoaded is still false (e.g. an auth state update)
    // and then mark critical content loaded.
    auth = { user: makeUser(1), profile: makeProfile("p-1") };
    view.rerender(<ArtworkCapabilityReader />);
    act(() => {
      markCriticalContentLoaded();
    });
    await Promise.resolve();

    expect(artworkCaps.load).toHaveBeenCalledTimes(1);
    expect(artworkCaps.signals[0]?.aborted).toBe(false);
  });

  it("defers capability refresh until contentLoaded when capabilities are already stored", async () => {
    artworkCaps.stored = true;
    render(<ArtworkCapabilityReader />);
    await Promise.resolve();
    expect(artworkCaps.load).not.toHaveBeenCalled();

    act(() => {
      markCriticalContentLoaded();
    });
    await waitFor(() => expect(artworkCaps.load).toHaveBeenCalledTimes(1));
  });
});
