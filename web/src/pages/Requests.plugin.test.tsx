import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  formResult,
  json,
  record,
  recordsPage,
  RequestTestApp,
  requestServer,
  systemStatus,
} from "@/components/requests/requestSystem.test-support";
import Requests from "./Requests";

const profile = vi.hoisted(() => ({ requests_allowed: true }));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p1", ...profile } }),
}));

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
  vi.useRealTimers();
  vi.unstubAllGlobals();
  profile.requests_allowed = true;
});

describe("Requests while a plugin runs them", () => {
  it("reads migrated history and current requests in one list, even for a blocked profile", async () => {
    profile.requests_allowed = false;
    const server = requestServer({
      "GET /request-system/status": () =>
        json(systemStatus({ plugin_id: "silo.requests.manual", allowed: false })),
      "GET /request-system/requests": () =>
        recordsPage([
          record({ id: "current", title: "Just requested", tmdb_id: 1 }),
          record({ id: "7", title: "From before", tmdb_id: 2, phase: "done", label: "" }),
        ]),
    });
    open("yours");
    expect(await screen.findByText("From before")).toBeInTheDocument();
    expect(screen.getByText("Just requested")).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "From before" })).toBeNull();
    expect(server.sent("GET /requests/mine")).toEqual([]);
  });

  it("shows a request for a title of any other type, in the plugin's words", async () => {
    requestServer({
      "GET /request-system/status": () =>
        json(systemStatus({ media_type_names: { music: "Records" } })),
      "GET /request-system/requests": () =>
        recordsPage([
          record({
            title: "Blue Harbor",
            media_type: "music",
            tmdb_id: undefined,
            external_ids: { musicbrainz: "mb-1" },
            creator: "The Lanterns",
            year: 1998,
            image_url: "https://covers.example/1.jpg",
          }),
        ]),
    });
    open("yours");
    expect(await screen.findByText("Records · The Lanterns · 1998")).toBeInTheDocument();
    // There is no title page to open.
    expect(screen.queryByRole("link", { name: "Blue Harbor" })).not.toBeInTheDocument();
    expect(document.querySelector('img[src="https://covers.example/1.jpg"]')).not.toBeNull();
  });

  it.each([
    { what: "decided by someone else, with others left", result: "refused", left: 1 },
    { what: "decided here, as the last one", result: "done", left: 0 },
  ])("keeps focus in the queue when a request leaves it: $what", async ({ result, left }) => {
    const asked = (id: string) =>
      record({
        id,
        title: id,
        mine: false,
        actions: [{ id: "no", kind: "decline", label: "Decline", needs_input: true }],
      });
    let waiting = [asked("First"), ...(left ? [asked("Second")] : [])];
    requestServer({
      "GET /request-system/status": () => json(systemStatus({ approves: ["movie"], waiting: 1 })),
      "GET /request-system/requests": () => recordsPage(waiting),
      "POST /request-system/actions": (body) => {
        if ((body as { preview?: boolean }).preview) return json(formResult([]));
        waiting = waiting.slice(1);
        return json({ result, message: "Answer from the plugin" });
      },
    });
    const user = open("queue");
    await user.click(await screen.findByRole("button", { name: "Decline: First" }));
    await user.click(await screen.findByRole("button", { name: "Send it" }));
    await waitFor(() =>
      expect(screen.queryByRole("button", { name: "Decline: First", hidden: true })).toBeNull(),
    );
    // A refusal stays on screen until the dialog is closed.
    if (result === "refused") await user.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const queue = screen.getAllByRole("tabpanel").at(-1)!;
    await waitFor(() => expect(queue).toContainElement(document.activeElement as HTMLElement));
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

  it("has words of its own for what the plugin leaves unnamed", async () => {
    const unnamed = (id: string, fields: Parameters<typeof record>[0]) =>
      record({ id, title: id, label: "", mine: false, ...fields });
    requestServer({
      "GET /request-system/status": () => json(systemStatus({ approves: ["movie"], waiting: 1 })),
      "GET /request-system/requests": () =>
        recordsPage([
          unnamed("Asked", {
            phase: "waiting",
            approval: "pending",
            actions: [
              { id: "ok", kind: "approve", label: "" },
              { id: "no", kind: "decline", label: "" },
            ],
          }),
          unnamed("Refused", {
            phase: "ended",
            approval: "declined",
            parts: [{ label: "Season 1", phase: "ended" }],
          }),
          unnamed("Fetched", { phase: "done", approval: "granted" }),
          unnamed("Stuck", {
            phase: "attention",
            approval: "granted",
            actions: [{ id: "again", kind: "retry", label: "" }],
          }),
        ]),
    });
    open("queue");
    await screen.findByText("Asked");
    const row = (title: string) =>
      within(screen.getByText(title).closest<HTMLElement>("[data-request-id]")!);
    expect(row("Asked").getByText("Waiting for approval")).toBeInTheDocument();
    // The badge, and the part it was asked for.
    expect(row("Refused").getAllByText("Declined")).toHaveLength(2);
    expect(row("Fetched").getByText("Available")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Approve: Asked" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Decline: Asked" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Try again: Stuck" })).toBeInTheDocument();
  });

  it("keeps the queue open to an approver whose own requests are blocked", async () => {
    profile.requests_allowed = false;
    requestServer({
      "GET /request-system/status": () =>
        json(systemStatus({ allowed: false, approves: ["movie"] })),
      "GET /request-system/requests": () => recordsPage([record({ mine: false })]),
    });
    open("queue");
    expect(await screen.findByRole("tab", { name: "Queue" })).toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Discover" })).toBeNull();
    // A title's page is closed to them, so its name is no link.
    expect(await screen.findByText("Requested Movie")).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "Requested Movie" })).toBeNull();
  });

  it("reads the queue again while it stays on screen", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let waiting = [record({ mine: false, title: "First in line" })];
    requestServer({
      "GET /request-system/status": () => json(systemStatus({ approves: ["movie"], waiting: 1 })),
      "GET /request-system/requests": () => recordsPage(waiting),
    });
    open("queue");
    await screen.findByText("First in line");
    waiting = [record({ id: "record-2", mine: false, title: "Asked since" }), ...waiting];
    await act(() => vi.advanceTimersByTimeAsync(61_000));
    expect(await screen.findByText("Asked since")).toBeInTheDocument();
  });

  it("goes on from the cursor", async () => {
    const server = requestServer({
      "GET /request-system/status": () => json(systemStatus()),
      "GET /request-system/requests": (_body, url) =>
        url.searchParams.get("cursor") === "next"
          ? recordsPage([record({ id: "b", title: "Second" })])
          : recordsPage([record({ id: "a", title: "First" })], "next"),
    });
    const user = open("yours");
    expect(await screen.findByText("First")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Load more" }));
    expect(await screen.findByText("Second")).toBeInTheDocument();
    expect(server.sent("GET /request-system/requests")).toHaveLength(2);
  });
});
