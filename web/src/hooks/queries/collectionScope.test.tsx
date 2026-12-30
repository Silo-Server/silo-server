import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";

import { beforeEach, describe, expect, it, vi } from "vitest";

import getCollectionOk from "../../../../contracts/api/v2/fixtures/get_collection_ok.json";
import {
  PERSONAL_SCOPE,
  SERVER_SCOPE,
  type CollectionDraft,
  type CollectionScope,
} from "@/lib/collections/scope";
import { adminCollectionList } from "@/test/fixtures/collectionAnswers";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";
import { useCollectionDraft, useScopeEditor } from "./collectionScope";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());

installV2Recorder();

const ETAG = '"/api/v2/collections/c1#1"';
let client: QueryClient;

function open(
  id: string | undefined,
  scope: CollectionScope = PERSONAL_SCOPE,
  existing = new QueryClient({ defaultOptions: { queries: { retry: false } } }),
) {
  client = existing;
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  );
  return renderHook(({ current }) => useScopeEditor(scope, current), {
    wrapper,
    initialProps: { current: id },
  });
}

function listing(posterUrl: string) {
  return { items: [{ ...getCollectionOk, poster_url: posterUrl }] };
}

beforeEach(() => {
  v2Recorder.answer("GET /api/v2/collections", listing("https://images.example/listed.png"));
});

describe("useScopeEditor (personal)", () => {
  it("keeps the first snapshot through a background refetch", async () => {
    const { result } = open("c1");
    await waitFor(() => expect(result.current.snapshot).toBeDefined());
    v2Recorder.answer("GET /api/v2/collections/{id}", {
      ...getCollectionOk,
      name: "Renamed elsewhere",
    });
    v2Recorder.answer("GET /api/v2/collections", listing("https://images.example/new.png"));
    v2Recorder.bump("/api/v2/collections/c1");

    await act(() => client.invalidateQueries());
    await waitFor(() => expect(v2Recorder.callsOf("GET /api/v2/collections/{id}")).toHaveLength(2));

    expect(result.current.snapshot!.etag).toBe(ETAG);
    expect(result.current.snapshot!.view.name).toBe("Rainy days");
    expect(result.current.snapshot!.view.posterUrl).toBe("https://images.example/listed.png");
  });

  it("reads the collection again when it opens on a copy another page cached", async () => {
    // The collection page read it moments ago, well inside the app's staleTime.
    const cached = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: 2 * 60_000 } },
    });
    await cached.fetchQuery({
      queryKey: PERSONAL_SCOPE.keys.snapshot("c1"),
      queryFn: () => PERSONAL_SCOPE.fetchSnapshot("c1"),
    });
    v2Recorder.answer("GET /api/v2/collections/{id}", {
      ...getCollectionOk,
      name: "Renamed elsewhere",
    });
    v2Recorder.bump("/api/v2/collections/c1");

    const { result } = open("c1", PERSONAL_SCOPE, cached);

    expect(result.current.snapshot).toBeUndefined();
    expect(result.current.isLoading).toBe(true);
    await waitFor(() => expect(result.current.snapshot).toBeDefined());
    expect(v2Recorder.callsOf("GET /api/v2/collections/{id}")).toHaveLength(2);
    expect(result.current.snapshot!.etag).toBe('"/api/v2/collections/c1#2"');
    expect(result.current.snapshot!.view.name).toBe("Renamed elsewhere");
    expect(result.current.isLoading).toBe(false);
  });
});

describe("useCollectionDraft create", () => {
  it("creates once: a Create after the collection exists sends nothing", async () => {
    v2Recorder.answer("GET /api/v2/admin/collections", adminCollectionList());
    client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(
      () => useCollectionDraft(SERVER_SCOPE, { kind: "manual", libraryId: 1 }),
      { wrapper },
    );
    act(() => result.current.setDraft((draft) => ({ ...draft, name: "Weekend" })));

    let first: Awaited<ReturnType<typeof result.current.create>> = null;
    await act(async () => {
      first = await result.current.create();
    });
    expect(first).toMatchObject({ id: expect.any(String) });
    let second: Awaited<ReturnType<typeof result.current.create>> = null;
    await act(async () => {
      second = await result.current.create();
    });
    expect(second).toBeNull();
    expect(v2Recorder.callsOf("POST /api/v2/admin/collections")).toHaveLength(1);
  });
});

describe("useCollectionDraft editing", () => {
  async function edit() {
    const snapshot = await PERSONAL_SCOPE.fetchSnapshot("c1");
    client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    return renderHook(() => useCollectionDraft(PERSONAL_SCOPE, { snapshot, kind: "manual" }), {
      wrapper,
    }).result;
  }

  it("keeps a conflict through a later read until Keep mine or Use theirs", async () => {
    const result = await edit();
    act(() => result.current.setDraft((draft) => ({ ...draft, name: "Mine" })));
    v2Recorder.answer("GET /api/v2/collections/{id}", { ...getCollectionOk, name: "Theirs" });
    await act(() => result.current.syncWithServer());
    expect(result.current.conflicts).toEqual(["name"]);
    // A title write reads the collection again; nothing new changed there.
    await act(() => result.current.syncWithServer());
    expect(result.current.conflicts).toEqual(["name"]);
    expect(result.current.draft.name).toBe("Mine");
    act(() => result.current.resolveConflicts("mine"));
    await act(() => result.current.syncWithServer());
    expect(result.current.conflicts).toEqual([]);
  });

  it("keeps an image changed while a save ran staged", async () => {
    const result = await edit();
    let release!: () => void;
    const held = new Promise<void>((resolve) => (release = resolve));
    v2Recorder.answer("PATCH /api/v2/collections/{id}", () => held.then(() => getCollectionOk));
    const poster = (sourceUrl: string) => (draft: CollectionDraft) => ({
      ...draft,
      artwork: { ...draft.artwork, poster: { sourceUrl } },
    });
    act(() => result.current.setDraft(poster("https://images.example/first.png")));
    let saving!: Promise<boolean>;
    act(() => {
      saving = result.current.save();
    });
    act(() => result.current.setDraft(poster("https://images.example/second.png")));
    release();
    await act(async () => {
      expect(await saving).toBe(true);
    });
    expect(v2Recorder.callsOf("PUT /api/v2/collections/{id}/poster")[0]!.form).toEqual({
      source_url: "https://images.example/first.png",
    });
    expect(result.current.draft.artwork).toEqual({
      poster: { sourceUrl: "https://images.example/second.png" },
    });
    expect(result.current.isDirty).toBe(true);
    expect(result.current.artworkErrors).toEqual({});
  });
});
