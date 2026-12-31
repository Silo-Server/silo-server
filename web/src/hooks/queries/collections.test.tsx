import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { expect, it, vi } from "vitest";

import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";
import { useAddItemToCollection } from "./collections";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());

installV2Recorder();

it("adds a title after the collection's last one", async () => {
  v2Recorder.answer("PATCH /api/v2/collections/{id}/items", undefined);
  const client = new QueryClient();
  const { result } = renderHook(() => useAddItemToCollection(), {
    wrapper: ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
  });

  await act(() => result.current.mutateAsync({ collectionId: "c1", mediaItemId: "movie-1" }));

  // The server picks the position. A position sent from here, such as 0, would
  // put the title in front of an order set by hand.
  expect(v2Recorder.callsOf("PATCH /api/v2/collections/{id}/items")).toEqual([
    expect.objectContaining({ path: "/api/v2/collections/c1/items", body: { add: ["movie-1"] } }),
  ]);
  expect(v2Recorder.callsOf("PUT /api/v2/collections/{id}/items/{item_id}")).toHaveLength(0);
});
