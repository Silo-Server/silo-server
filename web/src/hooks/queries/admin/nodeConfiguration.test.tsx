import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider, onlineManager } from "@tanstack/react-query";
import {
  act,
  cleanup,
  renderHook,
  waitFor,
  render,
  screen,
  fireEvent,
} from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  captureProfileRequestContext,
  setAccessToken,
  setRefreshToken,
  setProfileId,
  setProfileToken,
} from "@/api/client";
import type { StreamNode } from "@/api/types";
import { useDeleteNode } from "./nodes";
import { adminKeys } from "../keys";
import AdminNodes from "@/pages/AdminNodes";

// Routing settings have their own suite, and their unsaved-changes guard needs
// a data router these node-command tests do not mount.
vi.mock("@/pages/admin-settings/NodeRoutingSettings", () => ({
  NodeRoutingSettings: () => null,
}));
const node: StreamNode = {
  id: "17",
  config_etag: '"original"',
  name: "Synthetic",
  type: "proxy",
  url: "http://node.invalid",
  enabled: true,
  healthy: false,
  active_jobs: 0,
  group: null,
  max_jobs: null,
  max_bandwidth_kbps: null,
  egress_kbps: 0,
  last_health_check: null,
  created_at: "2026-09-06T00:00:00Z",
};
const reply = (body: unknown, etag?: string) =>
  new Response(JSON.stringify(body), {
    headers: { "Content-Type": "application/json", ...(etag ? { ETag: etag } : {}) },
  });
const saved = () => reply({ ...node, config_etag: '"saved"' }, '"saved"');
function fixture() {
  const client = new QueryClient({
    defaultOptions: { mutations: { retry: 3, retryDelay: 0 }, queries: { retry: false } },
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
  setAccessToken("synthetic");
  setRefreshToken("synthetic-refresh");
  setProfileId("a");
  setProfileToken("pin-a");
  onlineManager.setOnline(true);
});
afterEach(() => {
  cleanup();
  onlineManager.setOnline(true);
  vi.unstubAllGlobals();
});
it("queued deletion refuses same-profile PIN replacement without dispatch", async () => {
  onlineManager.setOnline(false);
  const fetchMock = vi.fn();
  vi.stubGlobal("fetch", fetchMock);
  const { result } = renderHook(useDeleteNode, fixture());
  const authority = captureProfileRequestContext();
  act(() => result.current.mutate({ node, authority }));
  act(() => {
    setProfileToken("pin-b");
    onlineManager.setOnline(true);
  });
  await waitFor(() => expect(result.current.isError).toBe(true));
  expect(fetchMock).not.toHaveBeenCalled();
});
it("mounted edit retains original validator across a later list and locks submitted draft", async () => {
  let listed = node;
  let finish!: (r: Response) => void;
  const writes: RequestInit[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn((_url: unknown, init: RequestInit) => {
      if (init.method === "PUT") {
        writes.push(init);
        return new Promise<Response>((r) => {
          finish = r;
        });
      }
      return Promise.resolve(reply({ items: [listed], page: { has_more: false } }));
    }),
  );
  const { client, wrapper: Wrapper } = fixture();
  render(
    <MemoryRouter>
      <Wrapper>
        <AdminNodes />
      </Wrapper>
    </MemoryRouter>,
  );
  fireEvent.click(await screen.findByRole("button", { name: "Edit Synthetic" }));
  const name = screen.getByDisplayValue("Synthetic");
  fireEvent.change(name, { target: { value: "Draft" } });
  listed = { ...node, config_etag: '"competitor"', name: "Competitor" };
  await act(async () => {
    await client.invalidateQueries({ queryKey: adminKeys.nodes() });
  });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(writes).toHaveLength(1));
  expect(new Headers(writes[0]!.headers).get("If-Match")).toBe('"original"');
  expect(JSON.parse(writes[0]!.body as string).name).toBe("Draft");
  expect(name).toBeDisabled();
  await act(async () => finish(saved()));
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
});
