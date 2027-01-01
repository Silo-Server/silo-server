import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import itemFixture from "../../../../contracts/api/v2/fixtures/get_catalog_item_ok.json";
import { catalogItemDetailFromV2 } from "@/api/v2/catalog";
import { createAppIntl, setAppIntl } from "@/i18n/format";
import { installPolicyStorageMocks, jsonResponse } from "@/pages/admin-policy/policyTestUtils";
import { catalogKeys, personKeys } from "./keys";
import { useRefreshPerson, useUpdatePersonMetadata } from "./people";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

// Person IDs can exceed Number.MAX_SAFE_INTEGER. Match the route's string ID.
const personId = "9007199254740993";
const oldPhoto = "https://images.example.test/old.jpg";
const credit = {
  person_id: personId,
  name: "Actor",
  character: "Lead",
  order: 0,
  photo_url: oldPhoto,
};

describe("person refresh and cached item credits", () => {
  const clients: QueryClient[] = [];
  beforeEach(installPolicyStorageMocks);
  afterEach(() => {
    cleanup();
    for (const client of clients.splice(0)) client.clear();
    vi.useRealTimers();
    vi.unstubAllGlobals();
    setAppIntl(createAppIntl("en", {}));
  });

  function setup() {
    const client = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: 120_000 } },
    });
    clients.push(client);
    client.setQueryData(personKeys.detail(personId), {
      id: personId,
      name: "Actor",
      photo_url: oldPhoto,
    });
    const detail = catalogItemDetailFromV2({ ...itemFixture, cast: [credit] });
    client.setQueryData(catalogKeys.itemDetail(detail.content_id), detail);
    const fetchMock = vi.fn<typeof fetch>(async (input) => {
      const path = String(input);
      if (path === `/api/v2/catalog/people/${personId}`) {
        return jsonResponse({ id: personId, name: "Actor", photo_url: oldPhoto });
      }
      return jsonResponse({ status: "queued", person_id: personId });
    });
    vi.stubGlobal("fetch", fetchMock);
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    return { client, fetchMock, wrapper };
  }

  it.each(["cache reset", "related items expire"] as const)(
    "stops queued refresh observation after %s",
    async (stopReason) => {
      vi.useFakeTimers();
      const { client, fetchMock, wrapper } = setup();
      const { result, unmount } = renderHook(() => useRefreshPerson(personId, false), { wrapper });
      await act(async () => {
        await result.current.mutateAsync();
      });
      unmount();
      await act(() => vi.advanceTimersByTimeAsync(3_000));
      expect(fetchMock.mock.calls.filter(([url]) => String(url).endsWith(personId))).toHaveLength(
        2,
      );

      if (stopReason === "cache reset") client.clear();
      else await act(() => vi.advanceTimersByTimeAsync(5 * 60_000));
      const requests = fetchMock.mock.calls.length;
      await act(() => vi.advanceTimersByTimeAsync(30_000));
      expect(fetchMock).toHaveBeenCalledTimes(requests);
      if (stopReason === "cache reset") expect(client.getQueryCache().getAll()).toHaveLength(0);
    },
  );

  it("shows an edit conflict's own sentence in a translated interface", async () => {
    const sentence = "TMDB ID is already assigned to Chris Evans (ID 42).";
    setAppIntl(createAppIntl("es", { "error.conflict": [{ type: 0, value: "Conflicto" }] }));
    const { fetchMock, wrapper } = setup();
    fetchMock.mockImplementation(async () =>
      jsonResponse(
        {
          type: "https://siloserver.org/docs/api/v2/problems/conflict",
          title: "Conflict",
          status: 409,
          detail: sentence,
        },
        409,
      ),
    );
    const { result } = renderHook(() => useUpdatePersonMetadata(personId), { wrapper });
    await act(async () => {
      // Any other conflict text is translated, which would drop the holder's name.
      await expect(result.current.mutateAsync({ tmdb_id: "16828" })).rejects.toThrow("Conflicto");
    });
    expect(toast.error).toHaveBeenCalledWith(sentence);
  });
});
