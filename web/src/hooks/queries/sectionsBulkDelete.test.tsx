import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";
import { useDeleteSections } from "./sections";

const apiMock = vi.hoisted(() => vi.fn());
const invalidateAdminCollectionQueriesMock = vi.hoisted(() => vi.fn());
const toastSuccessMock = vi.hoisted(() => vi.fn());
const toastWarningMock = vi.hoisted(() => vi.fn());
const toastErrorMock = vi.hoisted(() => vi.fn());

vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: apiMock,
}));

vi.mock("./collectionSurfaceRefresh", () => ({
  invalidateAdminCollectionQueries: invalidateAdminCollectionQueriesMock,
}));

vi.mock("sonner", () => ({
  toast: {
    success: toastSuccessMock,
    warning: toastWarningMock,
    error: toastErrorMock,
  },
}));

function renderDeleteSectionsHook() {
  const queryClient = new QueryClient({
    defaultOptions: { mutations: { retry: false }, queries: { retry: false } },
  });
  const invalidateQueries = vi.spyOn(queryClient, "invalidateQueries");
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  return { ...renderHook(() => useDeleteSections(), { wrapper }), invalidateQueries };
}

describe("useDeleteSections", () => {
  afterEach(() => {
    vi.clearAllMocks();
  });

  it("treats missing sections as deleted and reports unexpected failures", async () => {
    apiMock
      .mockResolvedValueOnce(undefined)
      .mockRejectedValueOnce(
        new V2ProblemError("deleteAdminSection", {
          type: "not_found",
          instance: "/api/v2/admin/sections/s1",
          title: "Not found",
          status: 404,
          detail: "Section not found",
        }),
      )
      .mockRejectedValueOnce(
        new V2ProblemError("deleteAdminSection", {
          type: "internal_error",
          instance: "/api/v2/admin/sections/s1",
          title: "Error",
          status: 500,
          detail: "Database unavailable",
        }),
      );
    invalidateAdminCollectionQueriesMock.mockResolvedValue(undefined);
    const { result } = renderDeleteSectionsHook();

    let response: unknown;
    await act(async () => {
      response = await result.current.mutateAsync(
        ["section-1", "section/2", "section-3"].map((id) => ({ id, etag: `"${id}"` })),
      );
    });

    expect(response).toEqual({
      requested: 3,
      deleted: 2,
      kept: 0,
      failed: 1,
      firstError: "Database unavailable",
      deletedIds: ["section-1", "section/2"],
      failedIds: ["section-3"],
    });
    expect(apiMock).toHaveBeenNthCalledWith(2, "DELETE /api/v2/admin/sections/{id}", {
      path: { id: "section/2" },
      headers: { "If-Match": '"section/2"' },
    });
    expect(toastWarningMock).toHaveBeenCalledWith("Deleted 2 of 3 sections", {
      description: "Database unavailable",
    });
    expect(toastErrorMock).not.toHaveBeenCalled();
    expect(invalidateAdminCollectionQueriesMock).toHaveBeenCalledTimes(1);
  });
});
