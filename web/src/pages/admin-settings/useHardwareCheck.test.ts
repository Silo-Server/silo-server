import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import { adminKeys } from "@/hooks/queries/keys";

import { useHardwareCheck } from "./useHardwareCheck";

const ACCEL = "playback.hw_accel";

let saved: Record<string, string>;
let draft: Record<string, string>;
let resolved: string;
let source: string;
let fail: boolean;

const form = {
  isLoading: false,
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
  saved = { [ACCEL]: "auto" };
  draft = {};
  resolved = "qsv";
  source = "local";
  fail = false;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = input instanceof Request ? input.url : String(input);
      if (url.includes("/server/status"))
        return Response.json({
          restart_required: true,
          restart_required_reasons: [`setting:${ACCEL}`],
        });
      if (fail) throw new Error("offline");
      const body = {
        resolved,
        source,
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

async function openPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const page = renderHook(() => useHardwareCheck(form), { wrapper });
  await waitFor(() => expect(page.result.current.state).toBe("current"));
  return { ...page, client, reopen: () => renderHook(() => useHardwareCheck(form), { wrapper }) };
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
it("shows the check of a saved change without a restart", async () => {
  const { result, rerender } = await openPage();
  saved = { [ACCEL]: "nvenc" };
  resolved = "nvenc";
  rerender();
  expect(result.current.state).toBe("checking");
  await pass(5_000);
  expect(result.current.state).toBe("current");
  expect(result.current.detection.data?.resolved).toBe("nvenc");
});

// Nodes poll for their settings, so one can answer for the old ones after a save.
it("waits for a transcode node to load a saved change", async () => {
  source = "transcode_node";
  saved = { [ACCEL]: "nvenc" };
  resolved = "nvenc";
  const { rerender, unmount, reopen } = await openPage();
  saved = { [ACCEL]: "auto" };
  rerender();
  await pass(10_000);
  // Leaving the page and coming back does not skip the wait.
  unmount();
  const { result } = reopen();
  await pass(10_000);
  expect(result.current.detection.isPlaceholderData).toBe(false);
  expect(result.current.state).toBe("checking");
  resolved = "qsv";
  await pass(20_000);
  expect(result.current.state).toBe("current");
  expect(result.current.detection.data?.resolved).toBe("qsv");
});

it("does not vouch for a chosen backend with a node that runs another one", async () => {
  source = "transcode_node";
  const { result, rerender } = await openPage();
  saved = { [ACCEL]: "nvenc" };
  rerender();
  await pass(40_000);
  expect(result.current.detection.data?.resolved).toBe("qsv");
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
  saved = draft;
  draft = {};
  rerender();
  await pass(5_000);
  expect(result.current.state).toBe("unknown");
});
