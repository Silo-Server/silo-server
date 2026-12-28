import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import StorageSettings from "./StorageSettings";

window.HTMLElement.prototype.hasPointerCapture ??= () => false;
window.HTMLElement.prototype.setPointerCapture ??= () => {};
window.HTMLElement.prototype.releasePointerCapture ??= () => {};
window.HTMLElement.prototype.scrollIntoView ??= () => {};

const settingsFormMock = vi.fn();
const createStorageTransitionMock = vi.fn();
const sourceHealthMock = vi.fn();
const transitionJobs: { data: unknown[] } = { data: [] };

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: (options: { keys: string[] }) => settingsFormMock(options),
}));

// Mirrors the server registry's restart prefixes: every artwork/s3 key restarts.
vi.mock("@/hooks/useRestartKeys", () => ({
  useRestartKeys: () => ({ has: (key: string) => /^(artwork|s3)\./.test(key) }),
}));

vi.mock("@/hooks/queries/admin/settings", () => ({
  useCheckAdminSettingsConnection: () => ({ isPending: false, mutateAsync: vi.fn() }),
  useAdminServerStatus: () => ({
    data: serverStatus.current?.artwork_storage
      ? {
          ...serverStatus.current,
          artwork_storage: { status_known: true, ...serverStatus.current.artwork_storage },
        }
      : serverStatus.current,
    isPending: serverStatus.isPending,
    isError: serverStatus.isError,
    refetch: serverStatus.refetch,
  }),
  useCreateStorageTransition: () => ({
    mutateAsync: createStorageTransitionMock,
    isPending: false,
  }),
  useStorageTransitionCapabilities: () => ({
    data: { state: "available", allowed: true },
    isPending: false,
    isError: false,
  }),
  useStorageTransitionSourceHealth: (...args: unknown[]) => sourceHealthMock(...args),
  useCancelStorageTransition: () => ({
    mutateAsync: vi.fn(),
    isPending: false,
  }),
}));

vi.mock("@/hooks/queries/admin/taskJobs", () => ({
  useAdminTaskJobs: () => ({ ...transitionJobs, isFetching: false, refetch: vi.fn() }),
}));

const serverStatus: {
  current:
    | {
        artwork_storage?: {
          backend?: string;
          locked: boolean;
          private_locked?: boolean;
          status_known?: boolean;
        };
      }
    | undefined;
  isPending: boolean;
  isError: boolean;
  refetch: ReturnType<typeof vi.fn>;
} = {
  current: { artwork_storage: { backend: "local", locked: false } },
  isPending: false,
  isError: false,
  refetch: vi.fn(),
};

function mockUncheckedSourceHealth() {
  sourceHealthMock.mockReturnValue({
    data: undefined,
    isPending: false,
    isFetching: false,
    isError: false,
    refetch: vi.fn(),
  });
}
mockUncheckedSourceHealth();

type FormOverrides = Partial<Record<string, unknown>>;

function mockForm(overrides: FormOverrides = {}) {
  const form = {
    isLoading: false,
    getValue: (key: string) => (key === "s3.public_url_auth" ? "presigned" : ""),
    getPersistedValue: () => "",
    setValue: vi.fn(),
    resetValue: vi.fn(),
    dirtyCount: 0,
    dirtyKeys: [],
    isDirty: () => false,
    isClearStaged: () => false,
    save: vi.fn(),
    discard: vi.fn(),
    isSaving: false,
    restartRequired: false,
    sensitiveConfigured: [],
    sensitiveManagedByEnv: [],
    envVar: () => undefined,
    sensitiveStatusReady: true,
    sensitiveStatusError: false,
    buildConnectionCheckRequest: vi.fn(),
    ...overrides,
  };
  settingsFormMock.mockReturnValue(form);
  return form;
}

type Staged = {
  values?: Record<string, string>;
  persisted?: Record<string, string>;
  dirty?: string[];
};

// A form holding `values`, with `dirty` keys staged over `persisted` ones.
function stageForm(
  { values = {}, persisted = {}, dirty = [] }: Staged,
  overrides: FormOverrides = {},
) {
  return mockForm({
    dirtyCount: dirty.length,
    dirtyKeys: dirty,
    isDirty: (key: string) => dirty.includes(key),
    getValue: (key: string) => values[key] ?? "",
    getPersistedValue: (key: string) => persisted[key] ?? "",
    ...overrides,
  });
}

const S3_WITH_LOCAL_PATH = {
  "artwork.storage_backend": "s3",
  "artwork.local_path": "/srv/silo/artwork",
};

describe("StorageSettings", () => {
  afterEach(() => {
    // Disclosures remember being opened; start every case collapsed.
    localStorage.clear();
    serverStatus.current = { artwork_storage: { backend: "local", locked: false } };
    serverStatus.isPending = false;
    serverStatus.isError = false;
    serverStatus.refetch.mockReset();
    transitionJobs.data = [];
    sourceHealthMock.mockReset();
    mockUncheckedSourceHealth();
  });

  it.each([
    ["loading", true, false],
    ["failed", false, true],
  ])("holds infrastructure editing while server lock status is %s", (state, isPending, isError) => {
    serverStatus.current = undefined;
    serverStatus.isPending = isPending;
    serverStatus.isError = isError;
    stageForm({
      dirty: ["s3.public_bucket"],
      values: { "s3.public_bucket": "new-artwork", "s3.public_url_auth": "presigned" },
    });

    render(<StorageSettings />);

    expect(screen.queryByRole("button", { name: "Save" })).not.toBeInTheDocument();
    expect(screen.queryByLabelText("Bucket")).not.toBeInTheDocument();
    expect(
      state === "failed"
        ? screen.getByRole("alert")
        : screen.getByRole("status", { name: "Loading settings" }),
    ).toBeInTheDocument();
  });

  it("queues an explicit start-fresh transition back to local storage", async () => {
    serverStatus.current = { artwork_storage: { backend: "s3", locked: true } };
    const form = stageForm({ values: S3_WITH_LOCAL_PATH });
    createStorageTransitionMock.mockResolvedValueOnce({ job: { id: "transition-1" } });
    render(<StorageSettings />);

    await userEvent.click(screen.getByRole("combobox", { name: "Storage backend" }));
    await userEvent.click(screen.getByRole("option", { name: "Local disk" }));

    expect(sourceHealthMock).toHaveBeenCalledWith(true, true);
    expect(
      screen.getByText(
        "The Backfill Metadata Images task downloads from saved provider URLs, not your old S3 bucket.",
      ),
    ).toBeInTheDocument();
    await userEvent.click(screen.getByRole("radio", { name: /Start fresh/ }));
    await userEvent.click(screen.getByRole("button", { name: "Start migration" }));

    await waitFor(() =>
      expect(createStorageTransitionMock).toHaveBeenCalledWith({
        policy: "start_fresh",
        values: {
          "artwork.storage_backend": "local",
          "artwork.local_path": "/srv/silo/artwork",
        },
      }),
    );
    expect(form.resetValue).toHaveBeenCalledWith("artwork.storage_backend");
    expect(form.resetValue).toHaveBeenCalledWith("artwork.local_path");
    expect(form.discard).not.toHaveBeenCalled();
    serverStatus.current = undefined;
  });

  it("opens an S3-to-S3 transition when a locked endpoint or bucket is saved", async () => {
    serverStatus.current = { artwork_storage: { backend: "s3", locked: true } };
    const form = stageForm(
      {
        dirty: ["s3.public_endpoint", "s3.public_bucket"],
        values: {
          "artwork.storage_backend": "s3",
          "s3.public_endpoint": "https://new-s3.example",
          "s3.public_bucket": "new-artwork",
          "s3.private_endpoint": "https://private.example",
          "s3.private_bucket": "private-artifacts",
          "s3.public_url_auth": "presigned",
        },
      },
      { dirtyKeys: [] },
    );
    createStorageTransitionMock.mockResolvedValueOnce({ job: { id: "transition-s3" } });
    render(<StorageSettings />);

    await userEvent.click(screen.getByRole("button", { name: "Review migration" }));

    const dialog = screen.getByRole("dialog", { name: "Change artwork storage" });
    expect(within(dialog).getByRole("group", { name: "Destination" })).toHaveTextContent(
      "New S3 location",
    );
    expect(within(dialog).getByRole("group", { name: "Destination" })).toHaveTextContent(
      "new-artwork · https://new-s3.example",
    );
    await userEvent.click(within(dialog).getByRole("button", { name: "Start migration" }));

    await waitFor(() =>
      expect(createStorageTransitionMock).toHaveBeenCalledWith({
        policy: "preserve_uploads",
        values: {
          "artwork.storage_backend": "s3",
          "s3.public_endpoint": "https://new-s3.example",
          "s3.public_bucket": "new-artwork",
        },
      }),
    );
    expect(form.resetValue).toHaveBeenCalledWith("s3.public_endpoint");
    expect(form.resetValue).toHaveBeenCalledWith("s3.public_bucket");
    serverStatus.current = undefined;
  });

  // The server clears the client address when artwork moves to another endpoint
  // and the request leaves it out, so the page must show that before the move.
  it("clears the client address with a new endpoint and sends it when typed again", () => {
    const address = "s3.public_signed_endpoint";
    const saved = {
      "artwork.storage_backend": "s3",
      "s3.public_endpoint": "https://old-s3.example",
      "s3.public_url_auth": "presigned",
      [address]: "https://apps.example",
    };
    serverStatus.current = { artwork_storage: { backend: "s3", locked: true } };
    const form = stageForm({ values: saved, persisted: saved });
    const { unmount } = render(<StorageSettings />);
    const endpoint = () => screen.getAllByLabelText("Endpoint")[0]!;

    fireEvent.change(endpoint(), { target: { value: "HTTPS://OLD-S3.example" } });
    expect(form.setValue).not.toHaveBeenCalledWith(address, "");
    fireEvent.change(endpoint(), { target: { value: "https://new-s3.example" } });
    expect(form.setValue).toHaveBeenCalledWith(address, "");
    unmount();

    const moved = stageForm({
      dirty: ["s3.public_endpoint", address],
      persisted: saved,
      values: { ...saved, "s3.public_endpoint": "https://new-s3.example", [address]: "" },
    });
    render(<StorageSettings />);
    fireEvent.change(screen.getByLabelText("Address clients download from"), {
      target: { value: "https://apps.example" },
    });
    expect(moved.setValue).toHaveBeenCalledWith(address, "https://apps.example", { stage: true });
    fireEvent.change(endpoint(), { target: { value: "https://old-s3.example" } });
    expect(moved.resetValue).toHaveBeenCalledWith(address);
  });

  it("routes a locked local path change through a local-to-local transition", async () => {
    serverStatus.current = { artwork_storage: { backend: "local", locked: true } };
    const form = stageForm({
      dirty: ["artwork.local_path"],
      persisted: { "artwork.local_path": "/srv/silo/artwork-old" },
      values: {
        "artwork.storage_backend": "local",
        "artwork.local_path": "/srv/silo/artwork-new",
        "s3.public_url_auth": "presigned",
      },
    });
    createStorageTransitionMock.mockResolvedValueOnce({ job: { id: "transition-local-path" } });
    render(<StorageSettings />);

    expect(screen.getByLabelText("Local storage path")).toBeEnabled();
    await userEvent.click(screen.getByRole("button", { name: "Review migration" }));

    const dialog = screen.getByRole("dialog", { name: "Change artwork storage" });
    expect(within(dialog).getByLabelText("Local storage path")).toHaveValue(
      "/srv/silo/artwork-new",
    );
    await userEvent.click(within(dialog).getByRole("button", { name: "Start migration" }));
    await waitFor(() =>
      expect(createStorageTransitionMock).toHaveBeenCalledWith({
        policy: "preserve_uploads",
        values: {
          "artwork.storage_backend": "local",
          "artwork.local_path": "/srv/silo/artwork-new",
        },
      }),
    );
    expect(form.save).not.toHaveBeenCalled();
  });

  it("keeps a saved credential when its input is emptied", async () => {
    const form = stageForm(
      {
        values: {
          "artwork.storage_backend": "s3",
          "s3.public_access_key": "draft",
          "s3.public_url_auth": "presigned",
        },
      },
      { sensitiveConfigured: ["s3.public_access_key", "s3.public_secret_key"] },
    );

    render(<StorageSettings />);

    const publicGroup = within(screen.getByRole("group", { name: "Public storage" }));
    const input = publicGroup.getByLabelText("Access key");

    // Deleting the draft means "keep the saved secret", never "clear it".
    await userEvent.clear(input);
    expect(form.resetValue).toHaveBeenCalledWith("s3.public_access_key");
    expect(form.setValue).not.toHaveBeenCalledWith("s3.public_access_key", "");
  });

  it.each([
    ["not_writable", /Silo can’t write to the new folder/],
    ["from_a_newer_server", /Couldn’t verify the destination storage/],
  ])("explains a failed migration with reason %s", (failure_reason, text) => {
    transitionJobs.data = [
      {
        id: "failed-transition",
        status: "failed",
        result_payload: {
          phase: "failed",
          failure_category: "target_check_failed",
          failure_reason,
        },
      },
    ];
    stageForm({});
    render(<StorageSettings />);

    expect(screen.getByText(text)).toBeVisible();
  });
});
