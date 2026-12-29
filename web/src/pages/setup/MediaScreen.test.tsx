import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";

import { MediaScreen } from "./MediaScreen";

window.HTMLElement.prototype.hasPointerCapture ??= () => false;
window.HTMLElement.prototype.setPointerCapture ??= () => {};
window.HTMLElement.prototype.releasePointerCapture ??= () => {};
window.HTMLElement.prototype.scrollIntoView ??= () => {};

const mocks = vi.hoisted(() => ({
  calls: [] as string[],
  settings: {} as Record<string, string>,
  saveSetupAnswers: vi.fn(),
  createLibrary: vi.fn(),
  onDone: vi.fn(),
}));

vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => ({ profileId: "main" }),
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: mocks.settings, isLoading: false, refetch: vi.fn() }),
  useAdminSensitiveStatus: () => ({ data: { configured: [], managed_by_env: [] } }),
  useUpdateServerSettings: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useAdminProfileMetadataLanguages: () => ({ data: { languages: [] }, isLoading: false }),
  useSaveSetupAnswers: () => mocks.saveSetupAnswers,
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  createLibrary: (...args: unknown[]) => mocks.createLibrary(...args),
  fetchAdminLibraries: () => Promise.resolve([]),
  fetchFilesystemBrowse: () => Promise.resolve({ entries: [] }),
  fetchLibraryProviders: () => Promise.resolve({ levels: {} }),
  libraryProviderDefaultsQuery: (type: string) => ({
    queryKey: ["library-provider-defaults", type],
    queryFn: () => Promise.resolve({ levels: { movie: [{ enabled: true, local: false }] } }),
  }),
  useAdminLibraries: () => ({ data: [], isError: false, refetch: vi.fn() }),
  useLibraryProviders: () => ({ data: undefined }),
  useLibraryProviderDefaults: () => ({ data: undefined, isLoading: false }),
  useDeleteLibrary: () => ({ mutate: vi.fn(), isPending: false }),
  useSetLibraryProviders: () => ({ mutateAsync: vi.fn() }),
  useUpdateLibrary: () => ({ mutateAsync: vi.fn() }),
  useLibraryCapabilities: () => ({ data: {} }),
}));
vi.mock("@/components/FolderBrowser", () => ({
  default: ({ open, onSelect }: { open: boolean; onSelect: (paths: string[]) => void }) =>
    open ? (
      <button type="button" onClick={() => onSelect(["/mnt/media/movies"])}>
        Pick movies folder
      </button>
    ) : null,
}));
vi.mock("./LibrarySettings", () => ({ LibrarySettings: () => null }));
vi.mock("./S3Dialog", () => ({ S3Dialog: () => null }));
vi.mock("./useFolderWatch", () => ({ useWatchedLibraries: () => new Map() }));
vi.mock("./useMediaRoot", () => ({
  useMediaRoot: () => ({
    isPending: false,
    isError: false,
    data: { state: "found", path: "/mnt" },
  }),
}));
vi.mock("./useStorageReady", () => ({
  useStorageReady: () => ({
    state: "ready",
    stillReady: () => Promise.resolve(true),
    backend: "local",
    locked: false,
    privateLocked: false,
    restart: vi.fn(),
    stopWaiting: vi.fn(),
    retry: vi.fn(),
  }),
}));
vi.mock("./SetupFrame", async (original) => ({
  ...(await original<typeof import("./SetupFrame")>()),
  SetupPage: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
}));

vi.stubGlobal(
  "ResizeObserver",
  class {
    observe() {}
    unobserve() {}
    disconnect() {}
  },
);

function renderMedia() {
  return render(
    <QueryClientProvider client={new QueryClient()}>
      <MediaScreen onDone={mocks.onDone} />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  mocks.calls = [];
  mocks.onDone.mockReset();
  mocks.settings = {
    "metadata.fallback_language": "en",
    "metadata.saved_languages": "",
  };
  mocks.saveSetupAnswers.mockReset().mockImplementation(async (values: Record<string, string>) => {
    mocks.calls.push(`save:${JSON.stringify(values)}`);
    return { restartRequired: false, current: true };
  });
  mocks.createLibrary.mockReset().mockImplementation(async () => {
    mocks.calls.push("createLibrary");
  });
});

it("saves staged metadata languages before creating a library", async () => {
  renderMedia();
  await userEvent.click(screen.getByRole("radio", { name: "Movies" }));
  await userEvent.click(screen.getByRole("button", { name: "Add folders" }));
  await userEvent.click(screen.getByRole("button", { name: "Pick movies folder" }));

  await userEvent.click(screen.getByRole("button", { name: "Other languages" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Fallback metadata language" }));
  await userEvent.click(await screen.findByRole("option", { name: "Original language" }));

  await userEvent.click(screen.getByRole("button", { name: "Add library" }));

  expect(mocks.calls).toEqual(['save:{"metadata.fallback_language":"original"}', "createLibrary"]);
});

it("does not create the library if saving metadata languages fails", async () => {
  mocks.saveSetupAnswers.mockRejectedValueOnce(new Error("settings write failed"));
  renderMedia();
  await userEvent.click(screen.getByRole("radio", { name: "Movies" }));
  await userEvent.click(screen.getByRole("button", { name: "Add folders" }));
  await userEvent.click(screen.getByRole("button", { name: "Pick movies folder" }));

  await userEvent.click(screen.getByRole("button", { name: "Other languages" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Fallback metadata language" }));
  await userEvent.click(await screen.findByRole("option", { name: "Original language" }));

  await userEvent.click(screen.getByRole("button", { name: "Add library" }));

  expect(mocks.createLibrary).not.toHaveBeenCalled();
  expect(screen.getByRole("alert")).toHaveTextContent("Couldn’t add this library.");
});

it("saves staged metadata languages when skipping library creation via Add media later", async () => {
  renderMedia();
  await userEvent.click(screen.getByRole("button", { name: "Other languages" }));
  await userEvent.click(screen.getByRole("combobox", { name: "Fallback metadata language" }));
  await userEvent.click(await screen.findByRole("option", { name: "Original language" }));

  await userEvent.click(screen.getByRole("button", { name: "Add media later" }));

  expect(mocks.saveSetupAnswers).toHaveBeenCalledWith({
    "metadata.fallback_language": "original",
  });
  expect(mocks.onDone).toHaveBeenCalledOnce();
});
