import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { v2Problem } from "@/api/v2/problems.test-support";
import type { RowDraft } from "@/lib/homeRows/rowDraft";
import { RowRefusedError } from "@/lib/homeRows/types";
import { useProfileHomeRowsAdapter } from "./useProfileHomeRowsAdapter";

const mocks = vi.hoisted(() => ({ request: vi.fn(), error: vi.fn() }));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.request,
}));
vi.mock("@/hooks/queries/libraries", () => ({
  useUserLibraries: () => ({ data: [], isError: false }),
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: mocks.error } }));

let saveError: unknown;

beforeEach(() => {
  vi.clearAllMocks();
  setAccessToken("token");
  setProfileId("parent");
  mocks.request.mockImplementation(async (operation: string) => {
    if (operation === "PUT /api/v2/profile/sections") throw saveError;
    return { items: [] };
  });
});

afterEach(() => {
  setProfileId(null);
  setAccessToken(null);
});

const blankRule: RowDraft = {
  sectionType: "custom_filter",
  title: "Star films",
  titleFollowsVariant: false,
  config: { groups: [{ match: "all", rules: [{ field: "title", op: "contains", value: "" }] }] },
  itemLimit: 20,
  hero: false,
};

async function addRow() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const { result } = renderHook(() => useProfileHomeRowsAdapter(), {
    wrapper: ({ children }: { children: ReactNode }) => (
      <MemoryRouter>
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      </MemoryRouter>
    ),
  });
  await waitFor(() => expect(result.current.canEdit).toBe(true));
  let outcome: unknown;
  await act(async () => {
    outcome = await result.current.create(blankRule).catch((error: unknown) => error);
  });
  return outcome;
}

// The dialog closes, and drops what the user built, once create resolves.
it("rejects a new row the server refuses, and says why", async () => {
  saveError = v2Problem(422, "validation_failed", "The request did not pass validation.", {
    errors: [{ location: "body.overrides", code: "invalid", detail: "title is blank" }],
  });
  expect(await addRow()).toBeInstanceOf(RowRefusedError);
  expect(mocks.error.mock.calls).toEqual([["Could not save your rows: title is blank"]]);
});

// Adding it again could save the row twice: the lost answer may have been a yes.
it("does not offer a row again when the save's answer was lost", async () => {
  saveError = new TypeError("Failed to fetch");
  expect(await addRow()).toEqual({ newIds: [expect.any(String)] });
  expect(mocks.error.mock.calls).toEqual([["Could not save your rows"]]);
});
