import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { StreamNode } from "@/api/types";
import type { AdminDownloadPreparationList } from "@/api/v2/adminDownloadPreparations";
import type {
  AdminDownloadDevice,
  AdminDownloadStorage,
  AdminDownloadStorageFile,
} from "@/api/v2/adminDownloadStorage";
import { V2ProblemError } from "@/api/v2/request";
import { makePreparation, makePreparationList } from "@/test/downloadPreparations";
import {
  makeDownloadDevice,
  makeStorage,
  makeStorageFile,
  makeStorageLocation,
} from "@/test/downloadStorage";

const mocks = vi.hoisted(() => ({
  storage: undefined as AdminDownloadStorage | undefined,
  files: [] as AdminDownloadStorageFile[],
  deleteFiles: vi.fn(),
  devices: [] as AdminDownloadDevice[],
  deviceQuery: vi.fn(),
  revoke: vi.fn(),
  nodes: [] as StreamNode[],
  preparations: undefined as AdminDownloadPreparationList | undefined,
  preparationAction: vi.fn(),
}));

function page<T>(items: T[]) {
  return {
    data: { pages: [{ items, page: { has_more: false } }] },
    isLoading: false,
    isError: false,
    hasNextPage: false,
    isFetchingNextPage: false,
    fetchNextPage: vi.fn(),
  };
}

vi.mock("@/hooks/queries/admin/downloadStorage", () => ({
  useAdminDownloadStorage: () => ({
    data: mocks.storage,
    isLoading: false,
    isError: false,
    refetch: vi.fn(),
  }),
  useAdminDownloadStorageFiles: () => page(mocks.files),
  useAdminDownloadStorageEvents: () => page([]),
  useAdminDownloadDevices: (query: unknown) => {
    mocks.deviceQuery(query);
    return page(mocks.devices);
  },
  useAdminDownloadDeviceEntries: () => page([]),
  useDeleteAdminDownloadStorageFiles: () => ({ mutate: mocks.deleteFiles, isPending: false }),
  useCleanUpAdminDownloadStorageLocation: () => ({
    mutate: vi.fn(),
    isPending: false,
    variables: undefined,
  }),
  useDeleteAdminDownloadStorageUntrackedFiles: () => ({
    mutate: vi.fn(),
    isPending: false,
  }),
  useRevokeAdminDownloads: () => ({ mutate: mocks.revoke, isPending: false }),
}));
vi.mock("@/hooks/queries/admin/nodes", () => ({
  useAdminNodes: () => ({ data: mocks.nodes, isLoading: false }),
  useUpdateNode: () => ({ mutate: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/queries/admin/downloadPreparations", () => ({
  useAdminDownloadPreparations: () => ({
    data: mocks.preparations,
    isLoading: false,
    isError: false,
  }),
  useAdminDownloadPreparationAction: () => ({
    mutate: mocks.preparationAction,
    isPending: false,
    variables: undefined,
  }),
}));
vi.mock("@/hooks/queries/admin/logs", () => ({
  useOperationalLogs: () => ({ data: { entries: [] }, isLoading: false, isFetching: false }),
}));
vi.mock("sonner", () => ({
  toast: { success: vi.fn(), info: vi.fn(), error: vi.fn() },
}));

import AdminDownloads from "./AdminDownloads";

function renderAt(path = "/admin/downloads") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <AdminDownloads />
    </MemoryRouter>,
  );
}

const scratchNode = makeStorageLocation({
  key: "node:9",
  kind: "node",
  name: "node-gpu-1",
  node_id: "9",
  dir: "/transcode/download-artifacts",
  dir_source: "default",
  usage: {
    ...makeStorageLocation().usage!,
    fs_used_bytes: 842e9,
    fs_total_bytes: 1000e9,
    shares_scratch: true,
    bytes: 471e9,
  },
  in_use_bytes: 389e9,
  cached_bytes: 44e9,
  untracked_files: 6,
  untracked_bytes: 38e9,
});

beforeEach(() => {
  vi.clearAllMocks();
  mocks.storage = makeStorage({ locations: [makeStorageLocation(), scratchNode] });
  mocks.files = [];
  mocks.devices = [makeDownloadDevice()];
  mocks.nodes = [];
  mocks.preparations = undefined;
});
afterEach(cleanup);

describe("AdminDownloads prepared files tab", () => {
  it("deletes cached files and keeps in-use ones unless asked", () => {
    mocks.files = [
      makeStorageFile({ id: "art-dune" }),
      makeStorageFile({
        id: "art-opp",
        title: "Oppenheimer",
        state: "in_use",
        waiting: 1,
        finished: 0,
        bytes: 11.8e9,
      }),
    ];
    renderAt("/admin/downloads?tab=files");
    fireEvent.click(screen.getByRole("checkbox", { name: "Select every listed file" }));
    fireEvent.click(screen.getByRole("button", { name: /Delete…/ }));
    const dialog = screen.getByRole("alertdialog");
    expect(within(dialog).getByText(/1 in use/)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete 1 cached file" }));
    expect(mocks.deleteFiles).toHaveBeenCalledWith(
      { ids: ["art-dune"], includeInUse: false },
      expect.any(Object),
    );

    fireEvent.click(within(dialog).getByRole("checkbox", { name: /Also delete the file in use/ }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete 2 files" }));
    expect(mocks.deleteFiles).toHaveBeenLastCalledWith(
      { ids: ["art-dune", "art-opp"], includeInUse: true },
      expect.any(Object),
    );
  });
});

describe("AdminDownloads preparation tab", () => {
  it("acts only on selected jobs the filters show", () => {
    mocks.preparationAction.mockReset();
    mocks.preparations = makePreparationList([
      makePreparation(),
      makePreparation({
        id: "art-q",
        state: "queued",
        progress: undefined,
        media_title: "Queued One",
      }),
    ]);
    renderAt("/admin/downloads?tab=preparation");

    fireEvent.click(screen.getByRole("checkbox", { name: "Select all shown jobs" }));
    fireEvent.click(screen.getByRole("button", { name: /Queued\s*1/ }));
    const toolbar = screen.getByRole("toolbar", { name: "Selected preparation jobs" });
    expect(within(toolbar).getByText("1 selected")).toBeInTheDocument();
    fireEvent.click(within(toolbar).getByRole("button", { name: /Pause 1/ }));
    expect(mocks.preparationAction).toHaveBeenLastCalledWith(
      { action: "pause", ids: ["art-q"] },
      expect.anything(),
    );
  });
});

describe("AdminDownloads device copies tab", () => {
  it("marks a signed-out device and removes it without waiting for it", () => {
    mocks.devices = [
      makeDownloadDevice({ device_id: "dev-tab", device_name: "Tablet", stale: false }),
      // Everything on it is already revoked, and it can never confirm that.
      makeDownloadDevice({ signed_out: true, copies: 0, finished: 0, waiting: 0, revoked: 12 }),
    ];
    renderAt("/admin/downloads?tab=devices");

    const row = (name: string) => within(screen.getByText(name).closest("tr")!);
    expect(row("Tablet").queryByText("Signed out")).toBeNull();
    expect(row("Pixel 8").getByText("Signed out")).toBeInTheDocument();

    fireEvent.click(row("Pixel 8").getByRole("button", { name: "Remove Pixel 8 from the list" }));
    // Nothing is newly revoked, so History would not keep a reason.
    expect(screen.queryByRole("textbox", { name: /Reason/ })).toBeNull();
    fireEvent.click(
      within(screen.getByRole("alertdialog")).getByRole("button", { name: "Remove" }),
    );
    expect(mocks.revoke).toHaveBeenLastCalledWith(
      {
        target: expect.objectContaining({ deviceId: "dev-pixel", remove: true }),
        reason: "",
      },
      expect.anything(),
    );

    // It signed in after the dialog opened, so removing it can only fail again.
    const [, { onError }] = mocks.revoke.mock.lastCall!;
    const detail = "The device is signed in; revoke its downloads instead.";
    act(() =>
      onError(
        new V2ProblemError("revokeAdminDownloads", {
          type: "https://siloserver.org/docs/api/v2/problems/conflict",
          title: "Conflict",
          status: 409,
          detail,
          instance: "",
        }),
      ),
    );
    expect(toast.error).toHaveBeenLastCalledWith(detail);
    expect(screen.queryByRole("alertdialog")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Signed out" }));
    expect(mocks.deviceQuery).toHaveBeenLastCalledWith(
      expect.objectContaining({ signed_out: true }),
    );
  });
});
