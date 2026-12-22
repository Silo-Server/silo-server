import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { settingsKeys } from "@/hooks/queries/keys";
import { SETTING_KEYS } from "@/lib/settingsContract";
import HomeScreenSettings from "./HomeScreenSettings";

const mocks = vi.hoisted(() => ({ request: vi.fn(), error: vi.fn(), success: vi.fn() }));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.request,
}));
vi.mock("sonner", () => ({ toast: { success: mocks.success, error: mocks.error } }));
vi.mock("@/hooks/queries/libraries", () => ({
  useUserLibraries: () => ({
    data: [
      { id: 1, name: "Movies", type: "movies" },
      { id: 2, name: "Anime", type: "series" },
    ],
    isPending: false,
    isError: false,
  }),
}));
vi.mock("@/hooks/queries/homeRows/useRowCollectionOptions", () => ({
  useProfileRowCollections: () => undefined,
}));

const saved = () =>
  mocks.request.mock.calls
    .filter(([operation]) => operation === "PUT /api/v2/settings/values/{key}")
    .map(([, args]) => (args as { body: { value: unknown } }).body.value);

beforeEach(() => {
  vi.clearAllMocks();
  setAccessToken("token");
  setProfileId("parent");
  mocks.request.mockImplementation(async (operation: string) => {
    if (operation === "GET /api/v2/home/capabilities") return { library_choice: true };
    if (operation === "GET /api/v2/settings/values/effective")
      return {
        items: [
          {
            key: SETTING_KEYS.UI_HOME_LIBRARIES,
            value: { exclude_library_ids: [] },
            source: "default",
          },
        ],
      };
    return { items: [], categories: {} };
  });
});

afterEach(() => {
  onlineManager.setOnline(true);
  setProfileId(null);
  setAccessToken(null);
});

function renderPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <HomeScreenSettings />
      </QueryClientProvider>
    </MemoryRouter>,
  );
  return client;
}

// The toast stays up through a profile switch.
it("undoes Libraries on Home only for the profile that saved it", async () => {
  const user = userEvent.setup();
  renderPage();
  await user.click(await screen.findByRole("button", { name: /libraries on home/i }));
  await user.click(screen.getByRole("checkbox", { name: "Anime" }));
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(mocks.success).toHaveBeenCalledOnce());
  expect(saved()).toEqual([{ exclude_library_ids: [2] }]);
  const undo = (mocks.success.mock.calls[0]![1] as { action: { onClick: () => void } }).action
    .onClick;

  setProfileId("child");
  await act(async () => undo());
  expect(saved()).toHaveLength(1);
  expect(mocks.error).toHaveBeenCalledOnce();

  setProfileId("parent");
  await act(async () => undo());
  expect(saved()).toEqual([{ exclude_library_ids: [2] }, { exclude_library_ids: [] }]);
});

it("takes back only its own change when another tab saved since", async () => {
  const user = userEvent.setup();
  let excluded: number[] = [];
  const answer = mocks.request.getMockImplementation()!;
  mocks.request.mockImplementation(async (operation: string, args: unknown) => {
    if (operation === "PUT /api/v2/settings/values/{key}")
      excluded = (args as { body: { value: { exclude_library_ids: number[] } } }).body.value
        .exclude_library_ids;
    if (operation !== "GET /api/v2/settings/values/effective") return answer(operation, args);
    const value = { exclude_library_ids: excluded };
    return { items: [{ key: SETTING_KEYS.UI_HOME_LIBRARIES, value, source: "profile" }] };
  });
  const client = renderPage();
  await user.click(await screen.findByRole("button", { name: /libraries on home/i }));
  await user.click(screen.getByRole("checkbox", { name: "Anime" }));
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(mocks.success).toHaveBeenCalledOnce());

  // Another tab leaves Movies out too, and the change event refreshes this one.
  excluded = [2, 1];
  await act(() => client.invalidateQueries({ queryKey: settingsKeys.all }));
  await screen.findByText(/Movies/);
  const undo = (mocks.success.mock.calls[0]![1] as { action: { onClick: () => void } }).action
    .onClick;
  await act(async () => undo());
  expect(saved()).toEqual([{ exclude_library_ids: [2] }, { exclude_library_ids: [1] }]);
});

it("lets Libraries on Home be saved again after a save made offline", async () => {
  const user = userEvent.setup();
  renderPage();
  await user.click(await screen.findByRole("button", { name: /libraries on home/i }));
  await user.click(screen.getByRole("checkbox", { name: "Anime" }));
  act(() => onlineManager.setOnline(false));
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(mocks.error).toHaveBeenCalled());

  act(() => onlineManager.setOnline(true));
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(saved()).toEqual([{ exclude_library_ids: [2] }]));
});
