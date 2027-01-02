import {
  onlineManager,
  QueryClient,
  QueryClientProvider,
  QueryObserver,
} from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { toast } from "sonner";
import {
  captureProfileRequestContext,
  reportProfileUnverified,
  setAccessToken,
  setProfileId,
  setProfileToken,
} from "@/api/client";
import type { ItemDetail } from "@/api/types";
import { V2TimeoutError } from "@/api/v2/request";
import { useCatalogItemDetail } from "./catalogRead";
import { catalogKeys } from "./keys";
import { useToggleWatchlist } from "./watchlist";

const request = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: request,
}));

afterEach(() => {
  vi.restoreAllMocks();
  setProfileToken(null);
  setAccessToken(null);
  setProfileId(null);
  onlineManager.setOnline(true);
  request.mockReset();
});

const key = catalogKeys.itemDetail("episode-1");
const detail = (saved: boolean) => ({
  user_state: { played: false, is_favorite: false, in_watchlist: saved },
});

function setup(saved: boolean) {
  setAccessToken("token");
  setProfileId("profile-a");
  const client = new QueryClient();
  client.setQueryData(key, detail(saved));
  const { result } = renderHook(
    () => ({ card: useToggleWatchlist("episode-1"), page: useToggleWatchlist("episode-1") }),
    {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  const inWatchlist = () => client.getQueryData<ItemDetail>(key)?.user_state?.in_watchlist;
  return { client, result, inWatchlist };
}

it("doesn't roll a failed removal back into another profile's detail", async () => {
  const { client, result, inWatchlist } = setup(true);
  let fail!: () => void;
  request.mockReturnValueOnce(
    new Promise((_, reject) => (fail = () => reject(new Error("offline")))),
  );
  act(() => result.current.card.mutate(true));
  await waitFor(() => expect(request).toHaveBeenCalledOnce());
  expect(inWatchlist()).toBe(false);

  setProfileId("profile-b");
  client.clear();
  client.setQueryData(key, detail(false));
  await act(async () => fail());
  await waitFor(() => expect(result.current.card.isPending).toBe(false));
  expect(inWatchlist()).toBe(false);
  expect(client.getQueryState(key)?.isInvalidated).toBe(false);
});

it("sends a removal from the page after the card's add, even when reported offline", async () => {
  const { result, inWatchlist } = setup(false);
  onlineManager.setOnline(false);
  let finish!: () => void;
  let finishRemoval!: () => void;
  request
    .mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)))
    .mockReturnValueOnce(new Promise<void>((resolve) => (finishRemoval = resolve)));
  act(() => result.current.card.mutate(false));
  await waitFor(() => expect(inWatchlist()).toBe(true));
  await act(async () => result.current.page.mutate(true));
  expect(request).toHaveBeenCalledOnce();
  expect(inWatchlist()).toBe(false);

  await act(async () => finish());
  await waitFor(() => expect(request).toHaveBeenCalledTimes(2));
  expect(request.mock.calls[1]?.[0]).toBe("DELETE /api/v2/watchlist/{item_id}");
  expect(inWatchlist()).toBe(false);
  await act(async () => finishRemoval());
});

it("uses each click's visible state for add, remove, add while the first add is pending", async () => {
  const { result, inWatchlist } = setup(false);
  let finish!: () => void;
  request.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
  const click = () => act(async () => result.current.page.mutate(inWatchlist()!));
  await click();
  await click();
  await click();
  await act(async () => finish());

  await waitFor(() => expect(request).toHaveBeenCalledTimes(3));
  expect(request.mock.calls.map(([operation]) => operation.split(" ")[0])).toEqual([
    "PUT",
    "DELETE",
    "PUT",
  ]);
  expect(inWatchlist()).toBe(true);
});

it("keeps a newer choice through failures and rolls back to the last confirmed state", async () => {
  const { result, inWatchlist } = setup(false);
  let finish!: () => void;
  let fail!: () => void;
  request
    .mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)))
    .mockRejectedValueOnce(new Error("remove failed"))
    .mockReturnValueOnce(
      new Promise((_, reject) => (fail = () => reject(new Error("add failed")))),
    );
  await act(async () => result.current.card.mutate(false));
  await act(async () => result.current.page.mutate(true));
  expect(inWatchlist()).toBe(false);
  await act(async () => result.current.page.mutate(false));
  expect(inWatchlist()).toBe(true);
  await act(async () => finish());
  expect(request).toHaveBeenCalledTimes(3);
  expect(inWatchlist()).toBe(true);
  await act(async () => fail());
  expect(inWatchlist()).toBe(true);
});

it("rolls back a failed removal after PIN reentry on the same profile", async () => {
  const { result, inWatchlist } = setup(true);
  const error = vi.spyOn(toast, "error");
  let fail!: () => void;
  request.mockReturnValueOnce(
    new Promise((_, reject) => (fail = () => reject(new Error("offline")))),
  );
  await act(async () => result.current.card.mutate(true));
  expect(inWatchlist()).toBe(false);
  setProfileToken("renewed");
  await act(async () => fail());
  expect(inWatchlist()).toBe(true);
  expect(error).toHaveBeenCalledOnce();
});

it("marks a failed change stale during a PIN prompt without fetching until reentry", async () => {
  const { client, result, inWatchlist } = setup(false);
  const prompt = new AbortController();
  const authority = captureProfileRequestContext()!;
  let fail!: () => void;
  request.mockReturnValueOnce(
    new Promise((_, reject) => (fail = () => reject(new Error("offline")))),
  );
  await act(async () => result.current.card.mutate(false));
  expect(inWatchlist()).toBe(true);
  reportProfileUnverified("profile-a", null, authority, prompt.signal);
  expect(captureProfileRequestContext()).toBeNull();
  const read = vi.fn(async () => detail(false));
  const options = { queryKey: key, queryFn: read, staleTime: Infinity };
  const unsubscribe = new QueryObserver(client, options).subscribe(() => undefined);
  try {
    await act(async () => fail());
    expect(read).not.toHaveBeenCalled();
    expect(client.getQueryState(key)?.isInvalidated).toBe(true);
    setProfileId("profile-a");
    setProfileToken("renewed");
  } finally {
    unsubscribe();
    prompt.abort();
  }
  await client.fetchQuery(options);
  expect(read).toHaveBeenCalledOnce();
  expect(inWatchlist()).toBe(false);
});

it("reconciles detail reloaded after switching away and back during an add", async () => {
  const { client, result, inWatchlist } = setup(false);
  let finish!: () => void;
  request.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
  await act(async () => result.current.page.mutate(false));
  setProfileId("profile-b");
  client.clear();
  setProfileId("profile-a");
  client.setQueryData(key, detail(false));
  await act(async () => finish());
  expect(inWatchlist()).toBe(true);
});

it("keeps a queued removal bound to the profile that chose it", async () => {
  const { client, result, inWatchlist } = setup(false);
  let finish!: () => void;
  request.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
  act(() => result.current.card.mutate(false));
  await waitFor(() => expect(inWatchlist()).toBe(true));
  await act(async () => result.current.page.mutate(true));
  setProfileId("profile-b");
  client.clear();
  client.setQueryData(key, detail(true));
  await act(async () => finish());
  await waitFor(() => expect(request).toHaveBeenCalledTimes(2));
  expect(request.mock.calls[1]?.[1].profileContext?.profileId).toBe("profile-a");
  expect(inWatchlist()).toBe(true);
});

it("keeps the pending choice on a detail page opened during the write", async () => {
  const { client, result } = setup(false);
  let finish!: () => void;
  request.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
  await act(async () => result.current.card.mutate(false));
  request.mockResolvedValueOnce({
    ...detail(false),
    content_id: "episode-1",
    title: "Pilot",
    cast: [],
    crew: [],
    versions: [],
    subtitles: [],
  });
  const page = renderHook(() => useCatalogItemDetail("episode-1", 7), {
    wrapper: ({ children }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
  });
  await waitFor(() => expect(page.result.current.data?.title).toBe("Pilot"));
  expect(page.result.current.data?.user_state?.in_watchlist).toBe(true);
  await act(async () => finish());
});

it("checks a timed-out add against the server and marks inactive copies stale", async () => {
  const { client, result, inWatchlist } = setup(false);
  const otherKey = catalogKeys.itemDetail("episode-1", 7);
  client.setQueryData(otherKey, detail(false));
  const read = vi.fn(async () => detail(true));
  const page = new QueryObserver(client, { queryKey: key, queryFn: read, staleTime: Infinity });
  const unsubscribe = page.subscribe(() => undefined);
  try {
    request.mockRejectedValueOnce(new V2TimeoutError("addToWatchlist", 10_000));
    await act(async () => result.current.card.mutate(false));
    await waitFor(() => expect(read).toHaveBeenCalledOnce());
    expect(inWatchlist()).toBe(true);
    expect(client.getQueryState(otherKey)?.isInvalidated).toBe(true);
  } finally {
    unsubscribe();
  }
});

it("defers a failed write's detail check offline and cancels it for a newer write", async () => {
  const { client, result, inWatchlist } = setup(false);
  let finishOldRead!: () => void;
  const oldRead = new Promise<ReturnType<typeof detail>>(
    (resolve) => (finishOldRead = () => resolve(detail(false))),
  );
  const read = vi.fn(async () => detail(true)).mockReturnValueOnce(oldRead);
  const page = new QueryObserver(client, { queryKey: key, queryFn: read, staleTime: Infinity });
  const unsubscribe = page.subscribe(() => undefined);
  try {
    onlineManager.setOnline(false);
    request.mockRejectedValueOnce(new TypeError("offline"));
    await act(async () => result.current.card.mutate(false));
    expect(inWatchlist()).toBe(false);
    expect(read).not.toHaveBeenCalled();
    await act(async () => onlineManager.setOnline(true));
    await waitFor(() => expect(read).toHaveBeenCalledOnce());
    let finishAdd!: () => void;
    request.mockReturnValueOnce(new Promise<void>((resolve) => (finishAdd = resolve)));
    await act(async () => result.current.card.mutate(false));
    await act(async () => finishOldRead());
    expect(inWatchlist()).toBe(true);
    expect(read).toHaveBeenCalledOnce();
    // The cancelled check still owes a fresh read after the new write.
    await act(async () => finishAdd());
    expect(read).toHaveBeenCalledTimes(2);
    expect(inWatchlist()).toBe(true);
  } finally {
    unsubscribe();
  }
});

it("finishes a detail page's first read when it opens during a watchlist write", async () => {
  const { client, result } = setup(false);
  let finish!: () => void;
  request.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
  await act(async () => result.current.card.mutate(false));

  let finishOldRead!: () => void;
  const oldRead = new Promise((resolve) => (finishOldRead = () => resolve(detail(false))));
  const page = new QueryObserver(client, {
    queryKey: catalogKeys.itemDetail("episode-1", 7),
    queryFn: vi.fn().mockReturnValueOnce(oldRead).mockResolvedValue(detail(true)),
  });
  const unsubscribe = page.subscribe(() => undefined);
  try {
    await act(async () => finish());
    await act(async () => finishOldRead());
    await waitFor(() => expect(page.getCurrentResult().data).toEqual(detail(true)));
  } finally {
    unsubscribe();
  }
});
