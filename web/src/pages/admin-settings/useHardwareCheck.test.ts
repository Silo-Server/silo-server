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
let status: { started_at: string; restart_required: boolean; restart_required_reasons: string[] };
let resolved: string;

const form = {
  isLoading: false,
  getValue: (key: string) => draft[key] ?? saved[key] ?? "",
  getPersistedValue: (key: string) => saved[key] ?? "",
  isDirty: (key: string) => key in draft,
};

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("synthetic-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
  setProfileToken("pin-a");
  saved = { [ACCEL]: "auto" };
  draft = {};
  status = {
    started_at: "2026-09-01T00:00:00Z",
    restart_required: false,
    restart_required_reasons: [],
  };
  resolved = "qsv";
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = input instanceof Request ? input.url : String(input);
      const body = url.includes("/hw-accel")
        ? {
            resolved,
            source: "local",
            intel_detected: true,
            render_devices: ["/dev/dri/renderD128"],
            detected_backends: [{ backend: resolved, verified: true }],
          }
        : status;
      return new Response(JSON.stringify(body), {
        headers: { "Content-Type": "application/json" },
      });
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

async function openPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const page = renderHook(() => useHardwareCheck(form), { wrapper });
  await waitFor(() => expect(page.result.current.state).toBe("current"));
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

it("waits for the restart, then for a check made after it", async () => {
  const { result, rerender, client } = await openPage();
  saved = { [ACCEL]: "nvenc" };
  status = {
    ...status,
    restart_required: true,
    restart_required_reasons: ["setting:playback.hw_accel"],
  };
  await act(() => client.invalidateQueries({ queryKey: adminKeys.serverStatus() }));
  rerender();
  await waitFor(() => expect(result.current.state).toBe("restart"));
  await waitFor(() => expect(result.current.detection.isFetching).toBe(false));
  expect(result.current.state).toBe("restart");

  resolved = "nvenc";
  status = {
    started_at: "2026-09-01T01:00:00Z",
    restart_required: false,
    restart_required_reasons: [],
  };
  await act(() => client.invalidateQueries({ queryKey: adminKeys.serverStatus() }));
  await waitFor(() => expect(result.current.state).toBe("current"));
  expect(result.current.detection.data?.resolved).toBe("nvenc");
});
