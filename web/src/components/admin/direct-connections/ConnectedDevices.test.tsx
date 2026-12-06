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
  it("polls only the first page and loads more from its cursor", async () => {
    handler = (url) =>
      url.searchParams.get("cursor") === "c1" ? page([4, 5], 50) : page([1, 2, 3], 50, "c1");
    mount();
    await advance();

    expect(calls).toHaveLength(1);
    expect(calls[0]!.searchParams.get("limit")).toBe("50");
    expect(calls[0]!.searchParams.has("q")).toBe(false);
    expect(calls[0]!.searchParams.has("cursor")).toBe(false);
    expect(screen.queryByRole("searchbox")).not.toBeInTheDocument();

    fireEvent.click(loadMore());
    await advance();
    expect(cursorCalls()).toHaveLength(1);
    expect(cursorCalls()[0]!.searchParams.get("cursor")).toBe("c1");
    expect(screen.getByText("Device 005")).toBeInTheDocument();

    await advance(15_000);
    expect(calls).toHaveLength(3);
    expect(cursorCalls()).toHaveLength(1);
  });

  it("shows a device that is on both the refreshed first page and an appended page once", async () => {
    let first = () => page([1, 2], 4, "c1");
    handler = (url) => (url.searchParams.get("cursor") === "c1" ? page([3, 4], 4) : first());
    mount();
    await advance();
    fireEvent.click(loadMore());
    await advance();
    expect(screen.getByText("Device 004")).toBeInTheDocument();

    first = () => page([1, 2, 3], 4, "c2");
    await advance(15_000);

    expect(screen.getAllByText("Device 003")).toHaveLength(1);
    expect(screen.getAllByText("Device 004")).toHaveLength(1);
  });

  it("reloads the page after the first page when a new device pushed a row out of it", async () => {
    let first = () => page([1, 2], 6, "f1");
    handler = (url) => {
      switch (url.searchParams.get("cursor")) {
        case "f1":
          return page([3, 4], 6, "a1");
        case "f2":
          return page([2, 3], 7, "f3");
        default:
          return first();
      }
    };
    mount();
    await advance();
    fireEvent.click(loadMore());
    await advance();
    expect(screen.getByText("Device 004")).toBeInTheDocument();

    // Device 000 joins the list ahead of the others: device 002 leaves the first page.
    first = () => page([0, 1], 7, "f2");
    await advance(15_000);
    fireEvent.click(loadMore());
    await advance();

    expect(cursorCalls().map((url) => url.searchParams.get("cursor"))).toEqual(["f1", "f2"]);
    expect(screen.getAllByText("Device 002")).toHaveLength(1);
    expect(screen.getAllByText("Device 003")).toHaveLength(1);
    expect(screen.queryByText("Device 004")).not.toBeInTheDocument();
  });

  it("offers Load more when a device joined after the last appended page", async () => {
    let first = () => page([1, 2], 4, "f1");
    let next = () => page([3, 4], 4);
    handler = (url) => (url.searchParams.get("cursor") === "f1" ? next() : first());
    mount();
    await advance();
    fireEvent.click(loadMore());
    await advance();
    expect(screen.getByText("Device 004")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Load more" })).not.toBeInTheDocument();

    // Device 005 joins after the rows shown: the first page's boundary does not move.
    first = () => page([1, 2], 5, "f1");
    next = () => page([3, 4, 5], 5);
    await advance(15_000);
    const offered = screen.queryByRole("button", { name: "Load more" }) !== null;
    expect(offered, "Load more after a device joined").toBe(true);
    fireEvent.click(loadMore());
    await advance();

    expect(cursorCalls().map((url) => url.searchParams.get("cursor"))).toEqual(["f1", "f1"]);
    expect(screen.getAllByText("Device 005")).toHaveLength(1);
    expect(screen.queryByRole("button", { name: "Load more" })).not.toBeInTheDocument();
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
