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
      { id: 3, name: "TV", type: "series" },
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

// The change event can reach this tab late, or not at all.
it("saves and undoes over another tab's change it hasn't heard of", async () => {
  const user = userEvent.setup();
  let excluded: number[] = [];
  let release: (() => void) | undefined;
  let holdNextRead = false;
  const answer = mocks.request.getMockImplementation()!;
  mocks.request.mockImplementation(async (operation: string, args: unknown) => {
    if (operation === "PUT /api/v2/settings/values/{key}")
      excluded = (args as { body: { value: { exclude_library_ids: number[] } } }).body.value
        .exclude_library_ids;
    if (operation !== "GET /api/v2/settings/values/effective") return answer(operation, args);
    if (holdNextRead) {
      holdNextRead = false;
      await new Promise<void>((resolve) => (release = resolve));
    }
    const value = { exclude_library_ids: excluded };
    return { items: [{ key: SETTING_KEYS.UI_HOME_LIBRARIES, value, source: "profile" }] };
  });
  const client = renderPage();
  await user.click(await screen.findByRole("button", { name: /libraries on home/i }));

  // Another tab left Movies out, and this tab's read of that is still under way.
  excluded = [1];
  holdNextRead = true;
  act(() => void client.invalidateQueries({ queryKey: settingsKeys.all }));
  await waitFor(() => expect(release).toBeDefined());
  expect(screen.getByRole("checkbox", { name: "Movies" })).not.toBeChecked();
  await user.click(screen.getByRole("checkbox", { name: "Anime" }));
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(saved()).toEqual([{ exclude_library_ids: [1, 2] }]));
  await act(async () => release!());
  await waitFor(() => expect(mocks.success).toHaveBeenCalledOnce());

  // It then puts Movies back and leaves library 9 out, which this tab hears nothing of.
  excluded = [2, 9];
  const undo = (mocks.success.mock.calls[0]![1] as { action: { onClick: () => void } }).action
    .onClick;
  await act(async () => undo());
  await waitFor(() => expect(saved().at(-1)).toEqual({ exclude_library_ids: [9] }));
});

it("doesn't leave out the last library another tab kept", async () => {
  const user = userEvent.setup();
  let excluded: number[] = [];
  const answer = mocks.request.getMockImplementation()!;
  mocks.request.mockImplementation(async (operation: string, args: unknown) => {
    if (operation !== "GET /api/v2/settings/values/effective") return answer(operation, args);
    const value = { exclude_library_ids: excluded };
    return { items: [{ key: SETTING_KEYS.UI_HOME_LIBRARIES, value, source: "profile" }] };
  });
  renderPage();
  await user.click(await screen.findByRole("button", { name: /libraries on home/i }));
  await user.click(screen.getByRole("checkbox", { name: "Anime" }));
  excluded = [1, 3];
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(mocks.error).toHaveBeenCalledOnce());
  expect(saved()).toEqual([]);
  // The dialog now shows the other tab's change, so it can say what is wrong.
  await waitFor(() => expect(screen.getByRole("checkbox", { name: "Movies" })).toBeChecked());
  expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();

  await user.click(screen.getByRole("checkbox", { name: "Movies" }));
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(saved()).toEqual([{ exclude_library_ids: [3, 2] }]));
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
