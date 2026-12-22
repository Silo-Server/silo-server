// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import type { components } from "@/api/v2/schema";
import { queryClient as appQueryClient } from "@/lib/query-client";

import { DirectConnectionsSection } from "./DirectConnectionsSection";

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: () => ({
    getValue: () => "",
    getPersistedValue: (key: string) => (key === "direct_connections.enabled" ? "true" : ""),
    setValue: vi.fn(),
    isDirty: () => false,
    dirtyCount: 0,
    save: vi.fn(),
    discard: vi.fn(),
    isSaving: false,
    loaded: true,
    isPending: false,
    loadError: false,
    retryLoad: vi.fn(),
    envVar: () => undefined,
  }),
}));

type Status = components["schemas"]["DirectConnectionsStatus"];

const status: Status = {
  enabled: true,
  hosts: [
    {
      host: { id: "api", name: "API", role: "api" },
      checked_at: "2026-11-01T10:00:00.000Z",
      features: [{ feature: "direct", kind: "local", state: "on" }],
      knobs: [{ env: "SILO_NET_DIRECT_UDP_PORT", default: "8094", effective: "8094" }],
      endpoint_candidates: { items: [{ endpoint: "198.51.100.20:8094", source: "announced" }] },
    },
  ],
};

function peer(n: number) {
  return {
    address_family: "ipv4",
    class: "direct",
    connected_at: "2026-11-01T10:00:00.000Z",
    device_id: `dev-${n}`,
    host: { id: "api", name: "API", role: "api" },
    local_port: 8094,
    peer_endpoint: "203.0.113.7:4000",
    user_id: "1",
    username: "alice",
  };
}

const failing = { status: false, peers: false };

function unavailable() {
  return new Response(
    JSON.stringify({ type: "about:blank", title: "Service Unavailable", status: 503 }),
    { status: 503, headers: { "Content-Type": "application/problem+json" } },
  );
}

const fetchMock = vi.fn((input: RequestInfo | URL) => {
  const url = new URL(input instanceof Request ? input.url : String(input), "http://localhost");
  const path = url.pathname;
  if (path.endsWith("/direct-connections/status"))
    return Promise.resolve(failing.status ? unavailable() : Response.json(status));
  if (path.endsWith("/direct-connections/peers"))
    return Promise.resolve(
      failing.peers
        ? unavailable()
        : Response.json({
            items: [1, 2, 3].map(peer),
            page: { has_more: false },
            total: 3,
            engine_running: true,
          }),
    );
  return Promise.reject(new Error(`unexpected request ${path}`));
});

/** Lets pending promises and timers run, then moves the fake clock on. */
async function advance(ms = 0) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

/** The app's own query defaults (one retry of a 503), as the screen runs with them. */
function mount() {
  const client = new QueryClient({ defaultOptions: appQueryClient.getDefaultOptions() });
  render(
    <QueryClientProvider client={client}>
      <DirectConnectionsSection />
    </QueryClientProvider>,
  );
}

const POLL_MS = 15_000;
const RETRY_MS = 2_000;

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("synthetic-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
  setProfileToken("pin-a");
  failing.status = false;
  failing.peers = false;
  vi.useFakeTimers();
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  fetchMock.mockClear();
});

describe("a poll that fails after a good one", () => {
  it("shows nothing of the last good status until a poll succeeds again", async () => {
    mount();
    await advance();
    expect(screen.getByText("198.51.100.20:8094")).toBeInTheDocument();
    expect(screen.getByText(/Last checked/)).toBeInTheDocument();
    expect(screen.queryAllByText("8094").length).toBeGreaterThan(0);

    failing.status = true;
    await advance(POLL_MS);
    await advance(RETRY_MS);

    const alerts = screen.queryAllByRole("alert").length;
    expect(alerts, "alerts after the failed status poll").toBeGreaterThan(0);
    expect(screen.queryByText("198.51.100.20:8094"), "address of the last good poll").toBeNull();
    expect(screen.queryAllByText("8094").length, "port value of the last good poll").toBe(0);
    expect(screen.queryByText(/Last checked/), "check time of the last good poll").toBeNull();

    failing.status = false;
    await advance(POLL_MS);
    expect(screen.getByText("198.51.100.20:8094")).toBeInTheDocument();
    expect(screen.queryAllByText("8094").length).toBeGreaterThan(0);
  });

  it("hides the device count until a poll succeeds again", async () => {
    mount();
    await advance();
    expect(screen.getByText("3 devices connected directly")).toBeInTheDocument();

    failing.peers = true;
    await advance(POLL_MS);
    await advance(RETRY_MS);

    const count = screen.queryByText("3 devices connected directly");
    expect(count, "count of the last good poll").toBeNull();

    failing.peers = false;
    await advance(POLL_MS);
    expect(screen.getByText("3 devices connected directly")).toBeInTheDocument();
  });
});
