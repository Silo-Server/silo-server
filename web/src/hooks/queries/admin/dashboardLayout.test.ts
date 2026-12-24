import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setRefreshToken, setProfileId, setProfileToken } from "@/api/client";
import {
  useAdminDashboardLayout,
  useResetAdminDashboardLayout,
  useSaveAdminDashboardLayout,
} from "./dashboardLayout";

const layout = { version: 1, entries: [{ id: "libraries", span: 7, rows: 4 }] };
const saved = { layout, updated_at: "2026-09-06T10:00:00.123Z" };
const absent = { layout: null, updated_at: null };
const response = (body: unknown, etag = '"A"') =>
  new Response(JSON.stringify(body), {
    headers: { "Content-Type": "application/json", ETag: etag },
  });
function fixture() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return {
    client,
    wrapper: ({ children }: { children: ReactNode }) =>
      createElement(QueryClientProvider, { client }, children),
  };
}
beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("synthetic-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
  setProfileToken("pin-a");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
it("serializes guarded v2 save/reset and refetches canonical data without fabricating a document from the acknowledgement", async () => {
  let canonical: unknown = absent;
  let canonicalTag = '"A"';
  let release!: () => void;
  const writes: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn().mockImplementation((_url: unknown, init: RequestInit) => {
      if (init.method === "PUT") {
        expect(new Headers(init.headers).get("If-Match")).toBe('"A"');
        // A reload while the save is in flight must not cancel it.
        expect(init.keepalive).toBe(true);
        writes.push("PUT");
        return new Promise<Response>((resolve) => {
          release = () => {
            canonical = saved;
            canonicalTag = '"B"';
            resolve(new Response(null, { status: 204, headers: { ETag: canonicalTag } }));
          };
        });
      }
      if (init.method === "DELETE") {
        writes.push("DELETE");
        canonical = absent;
        canonicalTag = '"C"';
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      return Promise.resolve(response(canonical, canonicalTag));
    }),
  );
  const { result } = renderHook(
    () => ({
      read: useAdminDashboardLayout(),
      save: useSaveAdminDashboardLayout(),
      reset: useResetAdminDashboardLayout(),
    }),
    fixture(),
  );
  await waitFor(() => expect(result.current.read.data).toEqual({ ...absent, etag: '"A"' }));
  act(() => {
    result.current.save.mutate(layout, result.current.read.data!.etag);
    result.current.reset.mutate();
  });
  await waitFor(() => expect(writes).toEqual(["PUT"]));
  act(() => release());
  await waitFor(() => expect(writes).toEqual(["PUT", "DELETE"]));
  await waitFor(() => expect(result.current.reset.isSuccess).toBe(true));
  expect(result.current.read.data).toEqual({ ...absent, etag: '"C"' });
});
