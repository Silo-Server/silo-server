import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { ItemDetail } from "@/api/types";
import { catalogKeys } from "./keys";
import { useToggleWatchlist } from "./watchlist";

const request = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: request,
}));

afterEach(() => {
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
});

it("sends a removal from the page after the card's add, even when reported offline", async () => {
  const { result, inWatchlist } = setup(false);
  onlineManager.setOnline(false);
  let finish!: () => void;
  request.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
  act(() => result.current.card.mutate(false));
  await waitFor(() => expect(inWatchlist()).toBe(true));
  await act(async () => result.current.page.mutate(true));
  expect(request).toHaveBeenCalledOnce();

  await act(async () => finish());
  await waitFor(() => expect(request).toHaveBeenCalledTimes(2));
  expect(request.mock.calls[1]?.[0]).toBe("DELETE /api/v2/watchlist/{item_id}");
  expect(inWatchlist()).toBe(false);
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
