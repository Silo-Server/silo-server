import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { StorageStep } from "./StorageStep";

const formMock = vi.fn();
const wizardMock = vi.fn();
vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: (...args: unknown[]) => formMock(...args),
}));
vi.mock("../WizardContext", () => ({ useWizardContext: () => wizardMock() }));
type ServerStatusResult = {
  data: unknown;
  isPending: boolean;
  isError: boolean;
  refetch?: () => void;
};
const serverStatusMock = vi.fn<() => ServerStatusResult>();
const fetchStatusMock = vi.fn();
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerStatus: () => serverStatusMock(),
  fetchAdminServerStatus: () => fetchStatusMock(),
  useCheckAdminSettingsConnection: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));
const restartMock = vi.fn();
vi.mock("@/hooks/queries/admin/serverRestart", () => ({
  useRequestServerRestart: () => ({ mutateAsync: restartMock, isPending: false }),
}));

const BOOT = "2026-11-17T10:00:00Z";
const REBOOT = "2026-11-17T10:00:20Z";

class ResizeObserverStub {
  observe() {}
  unobserve() {}
  disconnect() {}
}
globalThis.ResizeObserver ??= ResizeObserverStub as unknown as typeof ResizeObserver;

window.HTMLElement.prototype.hasPointerCapture ??= () => false;
window.HTMLElement.prototype.scrollIntoView ??= () => {};

function setup({
  dirtyKeys = [],
  saved = {},
  managedByEnv = {},
  configured = [],
}: {
  dirtyKeys?: string[];
  saved?: Record<string, string>;
  managedByEnv?: Record<string, string>;
  /** Secrets the server holds, which the snapshot leaves out. */
  configured?: string[];
} = {}) {
  const values: Record<string, string> = { ...saved };
  const markDone = vi.fn();
  const setSummary = vi.fn();
  const save = vi.fn().mockResolvedValue(undefined);
  const setValue = vi.fn((key: string, value: string) => {
    values[key] = value;
  });
  const resetValue = vi.fn((key: string) => {
    values[key] = saved[key] ?? "";
  });
  const buildConnectionCheckRequest = vi.fn((_keys: string[]) => ({}));
  wizardMock.mockReturnValue({ markDone, setSummary });
  formMock.mockReturnValue({
    isPending: false,
    buildConnectionCheckRequest,
    getValue: (key: string) => values[key] ?? "",
    getPersistedValue: (key: string) => saved[key] ?? "",
    setValue,
    resetValue,
    sensitiveConfigured: configured,
    sensitiveManagedByEnv: Object.keys(managedByEnv),
    envVar: (key: string) => managedByEnv[key],
    dirtyCount: 1,
    isSaving: false,
    save,
    isDirty: (key: string) => dirtyKeys.includes(key),
  });
  return { markDone, setSummary, save, setValue, resetValue, buildConnectionCheckRequest };
}

describe("StorageStep", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    fetchStatusMock.mockResolvedValue({ started_at: BOOT, restart_required: false });
    restartMock.mockResolvedValue({ status: "restart_requested" });
    serverStatusMock.mockReturnValue({
      data: { artwork_storage: { backend: "local", locked: false, status_known: true } },
      isPending: false,
      isError: false,
      refetch: vi.fn(),
    });
  });

  it("completes without S3 and reports local storage", async () => {
    const { markDone, setSummary, save } = setup();
    render(<StorageStep />);
    expect(screen.queryByLabelText("Bucket")).not.toBeInTheDocument();
    expect(screen.getByLabelText("Local storage path")).toBeEnabled();
    expect(setSummary).toHaveBeenCalledWith("storage", "Local storage");
    await userEvent.click(screen.getByRole("button", { name: /Continue/ }));
    await waitFor(() => expect(markDone).toHaveBeenCalledWith("storage"));
    expect(save).toHaveBeenCalledOnce();
  });

  describe("applying storage that needs a restart", () => {
    beforeEach(() => {
      vi.useFakeTimers({ shouldAdvanceTime: true });
    });
    afterEach(() => {
      vi.useRealTimers();
    });

    const pendingStorage = {
      started_at: BOOT,
      restart_required: true,
      restart_required_reasons: ["setting:s3.public_bucket"],
    };

    it("restarts Silo and continues once the new process answers", async () => {
      fetchStatusMock
        .mockResolvedValueOnce(pendingStorage)
        .mockResolvedValueOnce(pendingStorage)
        .mockRejectedValueOnce(new TypeError("Failed to fetch"))
        .mockResolvedValue({ started_at: REBOOT, restart_required: false });
      const { markDone, save } = setup({ dirtyKeys: ["s3.public_bucket"] });
      render(<StorageStep />);

      await userEvent.click(screen.getByRole("button", { name: /Continue/ }));

      await waitFor(() => expect(restartMock).toHaveBeenCalledOnce());
      expect(save).toHaveBeenCalledOnce();
      expect(screen.getByText("Applying storage settings")).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Skip for now" })).toBeDisabled();
      // An edit made now could not be saved before the step moves on.
      expect(screen.getByLabelText("Local storage path")).toBeDisabled();
      expect(screen.getByRole("switch", { name: "Keep provider artwork" })).toBeDisabled();
      expect(markDone).not.toHaveBeenCalled();

      await vi.advanceTimersByTimeAsync(5_000);
      await waitFor(() => expect(markDone).toHaveBeenCalledWith("storage"));
    });

    it("keeps polling while the restart request has not answered", async () => {
      fetchStatusMock
        .mockResolvedValueOnce(pendingStorage)
        .mockResolvedValue({ started_at: REBOOT, restart_required: false });
      restartMock.mockReturnValue(new Promise(() => {}));
      const { markDone } = setup({ dirtyKeys: ["s3.public_bucket"] });
      render(<StorageStep />);

      await userEvent.click(screen.getByRole("button", { name: /Continue/ }));
      await vi.advanceTimersByTimeAsync(5_000);

      await waitFor(() => expect(markDone).toHaveBeenCalledWith("storage"));
    });

    it("applies a pending storage change when the admin skips", async () => {
      fetchStatusMock
        .mockResolvedValueOnce(pendingStorage)
        .mockResolvedValue({ started_at: REBOOT, restart_required: false });
      const { markDone, save } = setup();
      render(<StorageStep />);

      await userEvent.click(screen.getByRole("button", { name: "Skip for now" }));

      await waitFor(() => expect(markDone).toHaveBeenCalledWith("storage"));
      expect(restartMock).toHaveBeenCalledOnce();
      expect(save).not.toHaveBeenCalled();
    });

    it("asks for a manual restart when Silo does not come back, and continues once it does", async () => {
      let back = false;
      fetchStatusMock.mockImplementation(async () =>
        back ? { started_at: REBOOT, restart_required: false } : pendingStorage,
      );
      restartMock.mockRejectedValue(new Error("restart unavailable"));
      const { markDone } = setup({ dirtyKeys: ["s3.public_bucket"] });
      render(<StorageStep />);

      await userEvent.click(screen.getByRole("button", { name: /Continue/ }));

      expect(await screen.findByRole("alert")).toHaveTextContent("Silo hasn’t restarted yet");
      expect(markDone).not.toHaveBeenCalled();

      back = true;
      await vi.advanceTimersByTimeAsync(5_000);
      await waitFor(() => expect(markDone).toHaveBeenCalledWith("storage"));
    });
  });
});
