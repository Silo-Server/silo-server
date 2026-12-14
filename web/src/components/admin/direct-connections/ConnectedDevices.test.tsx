// @vitest-environment jsdom
import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import type { components } from "@/api/v2/schema";

import { ConnectedDevices } from "./ConnectedDevices";

type Peer = components["schemas"]["DirectConnectionPeer"];

/** One device; numbers order the devices as the server does (one account, device ID ascending). */
function peer(n: number): Peer {
  const id = String(n).padStart(3, "0");
  return {
    address_family: "ipv4",
    class: "direct",
    connected_at: "2026-11-01T10:00:00.000Z",
    device_id: `dev-${id}`,
    device_name: `Device ${id}`,
    host: { id: "api", name: "API", role: "api" },
    local_port: 8094,
    peer_endpoint: "203.0.113.7:4000",
    user_id: "1",
    username: "alice",
  };
}

function page(rows: number[], total: number, next?: string) {
  return Response.json({
    items: rows.map(peer),
    page: next === undefined ? { has_more: false } : { has_more: true, next_cursor: next },
    total,
    engine_running: true,
  });
}

let handler: (url: URL) => Response;
const calls: URL[] = [];
const fetchMock = vi.fn((input: RequestInfo | URL) => {
  const url = new URL(input instanceof Request ? input.url : String(input), "http://localhost");
  calls.push(url);
  return Promise.resolve(handler(url));
});

/** Lets pending promises and zero-delay timers run, then moves the fake clock on. */
async function advance(ms = 0) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <ConnectedDevices />
    </QueryClientProvider>,
  );
}

const loadMore = () => screen.getByRole("button", { name: "Load more" });
const searchBox = () => screen.getByRole("searchbox");
const cursorCalls = () => calls.filter((url) => url.searchParams.has("cursor"));

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("synthetic-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
  setProfileToken("pin-a");
  calls.length = 0;
  vi.useFakeTimers();
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  fetchMock.mockClear();
  onlineManager.setOnline(true);
});

describe("ConnectedDevices", () => {
  it("loads more from the cursor and polls every loaded page", async () => {
    handler = (url) =>
      url.searchParams.get("cursor") === "c1" ? page([4, 5], 5) : page([1, 2, 3], 5, "c1");
    mount();
    await advance();

    expect(calls).toHaveLength(1);
    expect(calls[0]!.searchParams.get("limit")).toBe("50");
    expect(calls[0]!.searchParams.has("q")).toBe(false);
    expect(calls[0]!.searchParams.has("cursor")).toBe(false);
    expect(screen.queryByRole("searchbox")).not.toBeInTheDocument();

    fireEvent.click(loadMore());
    await advance();
    expect(cursorCalls().map((url) => url.searchParams.get("cursor"))).toEqual(["c1"]);
    expect(screen.getByText("Device 005")).toBeInTheDocument();

    await advance(15_000);
    expect(calls).toHaveLength(4);
    expect(cursorCalls().map((url) => url.searchParams.get("cursor"))).toEqual(["c1", "c1"]);
  });

  it("hides the count and Load more while a poll has failed", async () => {
    let failing = false;
    handler = (url) => {
      if (failing) return new Response(null, { status: 503 });
      return url.searchParams.get("cursor") === "c1" ? page([3], 3) : page([1, 2], 3, "c1");
    };
    mount();
    await advance();
    expect(loadMore()).toBeInTheDocument();

    failing = true;
    await advance(15_000);
    await advance();

    expect(screen.getByRole("alert")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Load more" })).not.toBeInTheDocument();
    expect(screen.queryByText(/^Showing /)).not.toBeInTheDocument();
  });

  it("keeps the search field while the admin uses it after the list shrinks to one page", async () => {
    let total = 51;
    handler = () => page([1, 2], total, "c1");
    mount();
    await advance();
    fireEvent.change(searchBox(), { target: { value: "a" } });
    await advance(250);

    total = 2;
    handler = (url) => (url.searchParams.has("q") ? page([1], 1) : page([1, 2], total));
    fireEvent.change(searchBox(), { target: { value: "" } });
    await advance(15_000);
    await advance();

    expect(screen.getByRole("searchbox")).toBeInTheDocument();
  });

  it("reads a failed search again with Try again", async () => {
    let failing = true;
    handler = (url) => {
      if (!url.searchParams.has("q")) return page([1, 2], 51, "c1");
      return failing ? new Response(null, { status: 503 }) : page([2], 1);
    };
    mount();
    await advance();
    fireEvent.change(searchBox(), { target: { value: "alice" } });
    await advance(250);
    await advance();
    expect(screen.getByRole("alert")).toBeInTheDocument();
    expect(screen.queryByText("Device 002")).not.toBeInTheDocument();

    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await advance();

    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.getByText("Device 002")).toBeInTheDocument();
  });

  it("searches after a pause, does not poll the search, and returns to the first page", async () => {
    handler = (url) => {
      switch (url.searchParams.get("q")) {
        case "alice":
          return page([1], 1);
        case "nobody":
          return page([], 0);
        default:
          return page([1, 2], 51, "c1");
      }
    };
    mount();
    await advance();
    expect(searchBox()).toBeInTheDocument();
    const searchCalls = () => calls.filter((url) => url.searchParams.has("q"));

    fireEvent.change(searchBox(), { target: { value: "alice" } });
    await advance(249);
    expect(searchCalls()).toHaveLength(0);
    await advance(1);
    expect(searchCalls()).toHaveLength(1);
    expect(searchCalls()[0]!.searchParams.get("q")).toBe("alice");

    await advance(15_000);
    expect(searchCalls()).toHaveLength(1);

    fireEvent.change(searchBox(), { target: { value: "nobody" } });
    await advance(250);
    await advance();
    expect(screen.getByText("No device matches “nobody”.")).toBeInTheDocument();

    fireEvent.change(searchBox(), { target: { value: "" } });
    await advance(250);
    expect(screen.queryByText(/No device matches/)).not.toBeInTheDocument();
    expect(screen.getByText("Device 002")).toBeInTheDocument();
  });

  it("refetches only the first page when the connection returns", async () => {
    handler = (url) => {
      if (url.searchParams.get("cursor") === "s1") return page([3], 60);
      if (url.searchParams.get("q") === "alice") return page([1, 2], 60, "s1");
      return page([1], 51, "c1");
    };
    mount();
    await advance();
    fireEvent.change(searchBox(), { target: { value: "alice" } });
    await advance(250);
    await advance();
    fireEvent.click(loadMore());
    await advance();
    expect(screen.getByText("Device 003")).toBeInTheDocument();

    const before = calls.length;
    onlineManager.setOnline(false);
    await advance(16_000);
    onlineManager.setOnline(true);
    await advance();

    const after = calls.slice(before);
    expect(after.length).toBeGreaterThan(0);
    expect(
      after.every((url) => !url.searchParams.has("q") && !url.searchParams.has("cursor")),
    ).toBe(true);
  });
});
