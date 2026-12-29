import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { useSetUnmatchedItemIgnored, useUnlinkedEpisodeFiles } from "./libraries";

const request = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: request,
}));

it("shows a newly ignored series even if the initial list arrives after Ignore", async () => {
  const client = new QueryClient();
  let finishRead!: () => void;
  const firstPage = new Promise<void>((resolve) => (finishRead = resolve));
  let ignored = false;
  request.mockImplementation(async (operation: string) => {
    if (operation.startsWith("PUT ")) {
      ignored = true;
      return;
    }
    if (!ignored) {
      await firstPage;
      return { items: [], total: 0 };
    }
    return { items: [{ file_id: "42" }], total: 1 };
  });
  const { result } = renderHook(
    () => ({ files: useUnlinkedEpisodeFiles(), ignore: useSetUnmatchedItemIgnored() }),
    {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );

  act(() => result.current.ignore.mutate({ contentId: "series:1", title: "Show", ignored: true }));
  await waitFor(() => expect(ignored).toBe(true));
  finishRead();
  await waitFor(() => expect(result.current.ignore.isSuccess).toBe(true));
  expect(result.current.files.data?.pages[0]?.total).toBe(1);
});
