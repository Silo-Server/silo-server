import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import { adminKeys } from "@/hooks/queries/keys";

import { useHardwareCheck } from "./useHardwareCheck";

const ACCEL = "playback.hw_accel";

let saved: Record<string, string>;
/** The settings the API server runs with. */
let running: Record<string, string>;
let draft: Record<string, string>;
let resolved: string;
let source: string;
let fail: boolean;
let hardwareRequests: number;

const form = {
  isLoading: false,
  loadError: false,
  getValue: (key: string) => draft[key] ?? saved[key] ?? "",
  getPersistedValue: (key: string) => saved[key] ?? "",
  isDirty: (key: string) => key in draft,
};

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("synthetic-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
  setProfileToken("pin-a");
  saved = { [ACCEL]: "auto", "playback.hw_device": "", "playback.ffmpeg_path": "" };
  running = saved;
  form.loadError = false;
  draft = {};
  resolved = "qsv";
  source = "local";
  fail = false;
  hardwareRequests = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = input instanceof Request ? input.url : String(input);
      if (url.includes("/server/status"))
        return Response.json({
          restart_required: true,
          restart_required_reasons: [`setting:${ACCEL}`],
        });
      hardwareRequests += 1;
      if (fail) throw new Error("offline");
      const body = {
        resolved,
        source,
        // As the server does: only its own check, and only of what is saved.
        ...(source === "local" && JSON.stringify(running) === JSON.stringify(saved)
          ? { checked_settings: saved }
          : {}),
        intel_detected: true,
        render_devices: ["/dev/dri/renderD128"],
        detected_backends: [{ backend: resolved, verified: true }],
      };
      return new Response(JSON.stringify(body), {
        headers: { "Content-Type": "application/json" },
      });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

async function openPage(state = "current") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const page = renderHook(() => useHardwareCheck(form), { wrapper });
  await waitFor(() => expect(page.result.current.state).toBe(state));
  return { ...page, client };
}

it.each([
  [ACCEL, "nvenc"],
  ["playback.hw_device", "/dev/dri/renderD129"],
  ["playback.ffmpeg_path", "/srv/tools/ffmpeg"],
])("does not vouch for an unsaved %s, and does again once it is undone", async (key, value) => {
  const { result, rerender } = await openPage();
  draft = { [key]: value };
  rerender();
  expect(result.current.state).toBe("draft");
  expect(result.current.detection.data?.render_devices).toEqual(["/dev/dri/renderD128"]);
  draft = {};
  rerender();
  expect(result.current.state).toBe("current");
});

const pass = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

// Only playback for Jellyfin apps waits for a restart. The check doesn't, so a
// restart nobody gets to must not hide its answer.
it("waits until the server runs a saved change, not for a restart", async () => {
  const { result, rerender } = await openPage();
  saved = { ...saved, "playback.hw_device": "/dev/dri/renderD129" };
  rerender();
  await pass(3_000);
  expect(result.current.state).toBe("checking");
  running = saved;
  await pass(6_000);
  expect(result.current.state).toBe("current");
});

// An older server never names the settings it checked, and one that can't read
// or load them doesn't either. Every request probes the hardware.
it("stops asking a server that never confirms the saved settings", async () => {
  running = {};
  const { result, client, rerender } = await openPage("checking");
  await pass(300_000);
  expect(hardwareRequests).toBe(3);
  expect(result.current.state).toBe("unknown");
  expect(result.current.detection.data?.render_devices).toEqual(["/dev/dri/renderD128"]);
  // Another saved combination gets its own tries.
  saved = { ...saved, [ACCEL]: "nvenc" };
  rerender();
  await pass(300_000);
  expect(hardwareRequests).toBe(6);
  // A later answer can still confirm it.
  running = saved;
  await act(() => client.invalidateQueries({ queryKey: adminKeys.hwAccel() }));
  await waitFor(() => expect(result.current.state).toBe("current"));
});

it("stops asking when a retry fails", async () => {
  running = {};
  const { result } = await openPage("checking");
  fail = true;
  await pass(300_000);
  expect(hardwareRequests).toBe(2);
  expect(result.current.state).toBe("unknown");
});

// A node can miss a reload, or have its own device under the same backend, and
// its answer says neither. No wait makes it proof.
it("never takes a transcode node's answer as a check of these settings", async () => {
  source = "transcode_node";
  saved = { ...saved, [ACCEL]: "qsv" };
  const { result, rerender } = await openPage("node");
  saved = { ...saved, "playback.hw_device": "/dev/dri/renderD129" };
  rerender();
  await pass(120_000);
  expect(result.current.state).toBe("node");
  expect(result.current.detection.data?.resolved).toBe("qsv");
});

it("does not vouch for settings that could not be read", async () => {
  const { result, rerender } = await openPage();
  form.loadError = true;
  rerender();
  expect(result.current.state).toBe("unknown");
});

it("does not vouch for an earlier answer once a new check fails", async () => {
  const { result, client } = await openPage();
  fail = true;
  await act(() => client.invalidateQueries({ queryKey: adminKeys.hwAccel() }));
  await waitFor(() => expect(result.current.state).toBe("unknown"));
  expect(result.current.detection.data?.render_devices).toEqual(["/dev/dri/renderD128"]);
});

it("has nothing to check once hardware acceleration is off", async () => {
  const { result, rerender } = await openPage();
  draft = { [ACCEL]: "none" };
  rerender();
  expect(result.current.state).toBe("unknown");
  saved = { ...saved, ...draft };
  draft = {};
  rerender();
  await pass(5_000);
  expect(result.current.state).toBe("unknown");
});
