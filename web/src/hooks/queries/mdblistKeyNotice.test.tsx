import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { toast } from "sonner";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { SERVER_SCOPE, type CollectionScope } from "@/lib/collections/scope";
import { firstSyncMessage, syncReasonText } from "@/lib/collections/copy";
import { adminCollectionList, adminSyncedCollection } from "@/test/fixtures/collectionAnswers";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";
import { useScopeEditor, useScopeSync } from "./collectionScope";
import { useMDBListLinkNeedsKey } from "./mdblistLinkCheck";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }));

installV2Recorder();

const KEY_TEXT = /Add an MDBList API key in Settings › Providers/;
const LINK = "https://mdblist.com/lists/alice/holiday-episodes";
const keyless = adminSyncedCollection("mdblist", {
  source_url: LINK,
  source_config: { mode: "mdblist_json", url: LINK },
});

function wrapper(client: QueryClient) {
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
}
let client: QueryClient;
beforeEach(() => {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.mocked(toast.warning).mockClear();
});

// An MDBList list that syncs only with the server's API key says so before
// it is created, after its first sync, on Sync now and on the saved list.
describe("MDBList API key notice", () => {
  it("checks a pasted link once it stops changing, and only a list link", async () => {
    v2Recorder.answer("GET /api/v2/admin/collections/mdblist/link", { needs_api_key: true });
    const { result, rerender } = renderHook(({ link }) => useMDBListLinkNeedsKey(link, true), {
      wrapper: wrapper(client),
      initialProps: { link: "https://mdblist.com/lists/al" },
    });
    rerender({ link: LINK });
    await waitFor(() => expect(result.current).toBe(true));
    const checks = v2Recorder.callsOf("GET /api/v2/admin/collections/mdblist/link");
    expect(checks).toHaveLength(1);
    expect(checks[0]?.query).toEqual({ url: LINK });

    rerender({ link: "not a link" });
    await waitFor(() => expect(result.current).toBe(false));
    expect(v2Recorder.callsOf("GET /api/v2/admin/collections/mdblist/link")).toHaveLength(1);
  });

  it("checks the link again once the editor reopens, so a key saved meanwhile counts", async () => {
    v2Recorder.answer("GET /api/v2/admin/collections/mdblist/link", { needs_api_key: true });
    const first = renderHook(() => useMDBListLinkNeedsKey(LINK, true), {
      wrapper: wrapper(client),
    });
    await waitFor(() => expect(first.result.current).toBe(true));
    first.unmount();

    v2Recorder.answer("GET /api/v2/admin/collections/mdblist/link", { needs_api_key: false });
    const second = renderHook(() => useMDBListLinkNeedsKey(LINK, true), {
      wrapper: wrapper(client),
    });
    await waitFor(() =>
      expect(v2Recorder.callsOf("GET /api/v2/admin/collections/mdblist/link")).toHaveLength(2),
    );
    await waitFor(() => expect(second.result.current).toBe(false));
  });

  it("stops warning when a later check of the link fails", async () => {
    v2Recorder.answer("GET /api/v2/admin/collections/mdblist/link", { needs_api_key: true });
    const { result } = renderHook(() => useMDBListLinkNeedsKey(LINK, true), {
      wrapper: wrapper(client),
    });
    await waitFor(() => expect(result.current).toBe(true));

    v2Recorder.answer("GET /api/v2/admin/collections/mdblist/link", () => {
      throw new Error("server unavailable");
    });
    await act(() => client.refetchQueries());
    await waitFor(() => expect(result.current).toBe(false));
  });

  it("names the key on a saved list whose sync read nothing", async () => {
    const saved = {
      ...keyless,
      last_sync_status: "warning",
      last_sync_reason: "mdblist_api_key_required",
    };
    v2Recorder.answer("GET /api/v2/admin/collections/{id}", saved);
    v2Recorder.answer("GET /api/v2/admin/collections", adminCollectionList(saved));
    const { result } = renderHook(() => useScopeEditor(SERVER_SCOPE as CollectionScope, "c1"), {
      wrapper: wrapper(client),
    });
    await waitFor(() => expect(result.current.snapshot).toBeDefined());
    const sync = result.current.snapshot!.view.sync!;
    expect(sync.reason).toBe("mdblist_api_key_required");
    expect(syncReasonText(sync.reason)).toMatch(KEY_TEXT);
  });

  it("names the key after Sync now and after the first sync", async () => {
    v2Recorder.answer("POST /api/v2/admin/collections/{id}/sync", {
      id: "run",
      collection_id: "c1",
      status: "warning",
      message: "",
      reason: "mdblist_api_key_required",
      items_added: 0,
      items_removed: 0,
      items_matched: 0,
      items_unmatched: 0,
      created_at: "2026-12-06T12:00:00Z",
    });
    const { result } = renderHook(() => useScopeSync(SERVER_SCOPE as CollectionScope), {
      wrapper: wrapper(client),
    });
    await act(() => result.current.mutateAsync("c1"));
    expect(toast.warning).toHaveBeenCalledWith(expect.stringMatching(KEY_TEXT));

    const first = firstSyncMessage({
      status: "warning",
      message: "",
      itemsMatched: 0,
      reason: "mdblist_api_key_required",
    });
    expect(first.tone).toBe("warning");
    expect(first.text).toMatch(KEY_TEXT);
  });
});
