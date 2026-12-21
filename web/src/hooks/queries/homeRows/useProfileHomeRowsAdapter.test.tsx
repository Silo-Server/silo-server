import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { useProfileHomeRowsAdapter } from "./useProfileHomeRowsAdapter";

const mocks = vi.hoisted(() => ({ request: vi.fn() }));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.request,
}));
vi.mock("@/hooks/queries/libraries", () => ({
  useUserLibraries: () => ({
    data: [
      { id: 1, name: "Movies", type: "movies" },
      { id: 2, name: "TV Shows", type: "series" },
    ],
    isPending: false,
    isError: false,
  }),
}));
vi.mock("./useRowCollectionOptions", () => ({ useProfileRowCollections: () => undefined }));

const section = (id: string, config: Record<string, unknown>) => ({
  id,
  section_type: "recently_added",
  title: id,
  featured: false,
  item_limit: 20,
  hidden: false,
  is_custom: false,
  customized: false,
  position: 0,
  config,
});

let libraryChoice: boolean;
let answerSetting: () => void;

beforeEach(() => {
  setAccessToken("token");
  setProfileId("profile");
  const settingRead = new Promise<void>((resolve) => (answerSetting = resolve));
  mocks.request.mockImplementation(async (operation: string) => {
    if (operation === "GET /api/v2/profile/sections/settings")
      return { items: [section("movies", {}), section("tv", { media_scope: "series" })] };
    if (operation === "GET /api/v2/home/capabilities") return { library_choice: libraryChoice };
    if (operation === "GET /api/v2/settings/values/effective") {
      await settingRead;
      return {
        items: [
          {
            key: SETTING_KEYS.UI_HOME_LIBRARIES,
            value: { exclude_library_ids: [2] },
            source: "profile",
            scope: "profile",
          },
        ],
      };
    }
    return { items: [], categories: {} };
  });
});

afterEach(() => {
  setProfileId(null);
  setAccessToken(null);
});

function renderAdapter() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return renderHook(useProfileHomeRowsAdapter, {
    wrapper: ({ children }: { children: ReactNode }) => (
      <MemoryRouter>
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      </MemoryRouter>
    ),
  }).result;
}

it("asks for no preview until it knows which rows Home shows, then only for those", async () => {
  libraryChoice = true;
  const adapter = renderAdapter();
  const peeks = () =>
    adapter.current.rows.filter((row) => adapter.current.peek?.(row)).map((row) => row.id);
  await waitFor(() => expect(adapter.current.rows).toHaveLength(2));
  await waitFor(() =>
    expect(mocks.request).toHaveBeenCalledWith(
      "GET /api/v2/settings/values/effective",
      expect.anything(),
    ),
  );
  expect(peeks()).toEqual([]);

  await act(async () => answerSetting());
  await waitFor(() => expect(peeks()).toEqual(["movies"]));
});

it("previews every row on a server without library choices", async () => {
  libraryChoice = false;
  const adapter = renderAdapter();
  await waitFor(() =>
    expect(adapter.current.rows.filter((row) => adapter.current.peek?.(row))).toHaveLength(2),
  );
});
