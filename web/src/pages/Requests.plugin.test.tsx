import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  json,
  record,
  recordsPage,
  RequestTestApp,
  requestServer,
  systemStatus,
  titlesRoute,
} from "@/components/requests/requestSystem.test-support";
import Requests from "./Requests";

const profile = vi.hoisted(() => ({ requests_allowed: true }));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p1", ...profile } }),
}));

const builtIn = (id: string, title: string, tmdb: number) => ({
  id,
  media_type: "movie",
  tmdb_id: tmdb,
  title,
  status: "approved",
  outcome: "active",
  state: "approved",
  targets: [],
  created_at: "2026-11-01T10:00:00Z",
  updated_at: "2026-11-01T10:00:00Z",
});

function open(tab: string) {
  render(
    <RequestTestApp path={`/requests?tab=${tab}`}>
      <Requests />
    </RequestTestApp>,
  );
  return userEvent.setup();
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  profile.requests_allowed = true;
});

describe("Requests while a plugin runs them", () => {
  it("lists the plugin's requests and the built-in ones still open, each once", async () => {
    const mine = record({ id: "plugin-1", title: "From the plugin", tmdb_id: 1 });
    requestServer({
      "GET /request-system/status": () => json(systemStatus()),
      "GET /request-system/requests": () => recordsPage([mine]),
      // The older list holds both systems' requests.
      "GET /requests/mine": () =>
        json({
          items: [builtIn("plugin-1", "From the plugin", 1), builtIn("7", "From before", 2)],
          page: { has_more: false },
        }),
      "POST /request-system/titles": titlesRoute({ 1: { records: [mine] } }),
    });
    open("yours");
    const earlier = await screen.findByRole("region", { name: "Earlier requests" });
    expect(within(earlier).getByText("From before")).toBeInTheDocument();
    expect(screen.getAllByText("From the plugin")).toHaveLength(1);
    expect(screen.getByText("Label from the plugin")).toBeInTheDocument();
  });

  it("opens the queue to someone who approves, and to nobody else", async () => {
    const waiting = record({
      mine: false,
      requester: "Sam",
      actions: [{ id: "ok", kind: "approve", label: "Allow it" }],
    });
    const routes = {
      "GET /request-system/requests": () => recordsPage([waiting]),
      "GET /requests/discover": () => json({ items: [], row_order: [] }),
    };
    const server = requestServer({
      ...routes,
      "GET /request-system/status": () => json(systemStatus({ approves: ["movie"], waiting: 1 })),
    });
    open("queue");
    expect(await screen.findByText("Sam")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: /^Queue/ })).toHaveTextContent("1, 1 needs approval");
    expect(screen.getByRole("button", { name: "Allow it: Requested Movie" })).toBeInTheDocument();
    const list = server.calls.find((call) => call.route === "GET /request-system/requests");
    expect(list?.url.searchParams.get("view")).toBe("queue");

    cleanup();
    const other = requestServer({
      ...routes,
      "GET /request-system/status": () => json(systemStatus()),
    });
    open("queue");
    await waitFor(() =>
      expect(screen.getByRole("tab", { name: "Discover" })).toHaveAttribute(
        "aria-selected",
        "true",
      ),
    );
    expect(screen.queryByRole("tab", { name: "Queue" })).toBeNull();
    expect(other.sent("GET /request-system/requests")).toEqual([]);
  });

  it("keeps the queue open to an approver whose own requests are blocked", async () => {
    profile.requests_allowed = false;
    requestServer({
      "GET /request-system/status": () =>
        json(systemStatus({ allowed: false, approves: ["movie"] })),
      "GET /request-system/requests": () => recordsPage([]),
      "GET /requests/mine": () => json({ items: [], page: { has_more: false } }),
    });
    open("queue");
    expect(await screen.findByRole("tab", { name: "Queue" })).toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Discover" })).toBeNull();
  });

  it("goes on from the cursor", async () => {
    const server = requestServer({
      "GET /request-system/status": () => json(systemStatus()),
      "GET /request-system/requests": (_body, url) =>
        url.searchParams.get("cursor") === "next"
          ? recordsPage([record({ id: "b", title: "Second" })])
          : recordsPage([record({ id: "a", title: "First" })], "next"),
      "GET /requests/mine": () => json({ items: [], page: { has_more: false } }),
    });
    const user = open("yours");
    expect(await screen.findByText("First")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Load more" }));
    expect(await screen.findByText("Second")).toBeInTheDocument();
    expect(server.sent("GET /request-system/requests")).toHaveLength(2);
  });
});

it("uses only the built-in operations while no plugin runs", async () => {
  const server = requestServer({
    "GET /request-system/status": () => json(systemStatus({ active: false, approves: [] })),
    "GET /requests/mine": () =>
      json({ items: [builtIn("7", "A Movie", 2)], page: { has_more: false } }),
  });
  open("yours");
  expect(await screen.findByText("A Movie")).toBeInTheDocument();
  expect(screen.getByText("On the way")).toBeInTheDocument();
  expect(
    server.calls
      .map((call) => call.route)
      .filter((route) => route.includes("/request-system/") && !route.endsWith("/status")),
  ).toEqual([]);
});
