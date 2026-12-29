import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { AdminLogSnapshotMessage } from "@/api/types";
import AdminLogs from "./AdminLogs";
import { formatDateTime } from "./AdminLogs.format";

vi.mock("@/hooks/useAuth", () => ({ useOptionalAuth: () => null }));
vi.mock("@/api/v2/adminLogsSocket", async (original) => ({
  ...(await original<object>()),
  mintAdminLogsSocketTicket: async () => ({ ticket: "test" }),
}));
const historyPage = vi.hoisted(() => ({ loaded: false }));
// The inactive Application query can already have a cached page.
vi.mock("@/hooks/queries/admin/logs", () => ({
  useOperationalLogs: () => ({ data: { entries: [] } }),
  useAuditLogs: () => ({ data: historyPage.loaded ? { entries: [] } : undefined }),
}));

class LogSocket {
  static current: LogSocket;
  static OPEN = 1;
  readyState = 1;
  onopen!: () => void;
  onmessage!: (event: MessageEvent) => void;
  constructor() {
    LogSocket.current = this;
  }
  close() {
    this.readyState = 3;
  }
}

async function openStream() {
  await act(async () => {
    await vi.runOnlyPendingTimersAsync();
  });
  act(() => LogSocket.current.onopen());
}

function snapshot(message: AdminLogSnapshotMessage) {
  act(() =>
    LogSocket.current.onmessage(new MessageEvent("message", { data: JSON.stringify(message) })),
  );
}

function metric(label: string) {
  return screen.getByText(label).nextElementSibling?.textContent;
}

afterEach(() => {
  cleanup();
  setProfileId(null);
  setAccessToken(null);
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("counts only loaded playback logs for the current session and history page", async () => {
  vi.useFakeTimers();
  vi.stubGlobal("WebSocket", LogSocket);
  setAccessToken("synthetic-admin");
  setProfileId("profile-a");
  const page = () => (
    <MemoryRouter initialEntries={["/admin/logs?playback_session_id=demo-a"]}>
      <AdminLogs />
    </MemoryRouter>
  );
  const { rerender } = render(page());

  await openStream();
  expect(screen.queryAllByText("Count not loaded")).toHaveLength(3);
  snapshot({
    type: "snapshot",
    stream: "app",
    entries: [
      {
        id: 1,
        timestamp: "2026-12-27T02:30:00Z",
        playback_session_id: "demo-a",
        level: "info",
        component: "ffmpeg",
        message: "Started",
      },
    ],
  });
  expect(metric("FFmpeg Logs")).toBe("1");
  expect(metric("Audit Logs")).toBe("Count not loaded");

  fireEvent.mouseDown(screen.getByRole("tab", { name: "Audit" }), { button: 0 });
  await openStream();
  expect(metric("Application Logs")).toBe("1");
  expect(metric("Last Seen")).toBe(formatDateTime("2026-12-27T02:30:00Z"));
  expect(metric("Audit Logs")).toBe("Count not loaded");
  snapshot({
    type: "snapshot",
    stream: "audit",
    entries: [
      {
        id: 2,
        timestamp: "2026-12-27T02:34:51Z",
        playback_session_id: "demo-a",
        client_ip: "",
        method: "GET",
        path: "/example",
        status_code: 200,
        duration_ms: 1,
      },
    ],
  });
  expect(metric("Audit Logs")).toBe("1");
  expect(metric("First Seen")).toBe(formatDateTime("2026-12-27T02:30:00Z"));
  expect(metric("Last Seen")).toBe(formatDateTime("2026-12-27T02:34:51Z"));

  fireEvent.click(screen.getByRole("button", { name: "Browse log history" }));
  expect(metric("Audit Logs")).toBe("Count not loaded");
  expect(screen.queryByText("Last Seen")).toBeNull();
  historyPage.loaded = true;
  rerender(page());
  expect(metric("Application Logs")).toBe("Count not loaded");
  expect(metric("FFmpeg Logs")).toBe("Count not loaded");
  expect(metric("Audit Logs")).toBe("0");

  fireEvent.change(screen.getByPlaceholderText("Playback Session ID"), {
    target: { value: "demo-b" },
  });
  expect(screen.getAllByText("Count not loaded")).toHaveLength(3);
  expect(screen.queryByText("Last Seen")).toBeNull();
});
