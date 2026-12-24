// @vitest-environment jsdom

import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { useHasUnsavedChanges } from "./useUnsavedChanges";
import { useSettingsForm } from "./useSettingsForm";
import { useStepSubmit } from "@/pages/setup-wizard/useStep";

const { mutateAsync, markDone, snapshot, authority, saveBaseline } = vi.hoisted(() => ({
  mutateAsync: vi.fn(),
  markDone: vi.fn(),
  // The snapshot the next save is guarded against.
  saveBaseline: { current: undefined as Record<string, string> | undefined },
  snapshot: { loaded: true, values: undefined as Record<string, string> | undefined },
  authority: { profileId: "profile-a" },
}));
vi.mock("@/pages/setup-wizard/WizardContext", () => ({
  useWizardContext: () => ({ markDone }),
}));
vi.mock("@/api/client", () => ({
  captureProfileRequestContext: () => ({
    serverOrigin: "https://example.invalid",
    authContextVersion: 1,
    profileId: authority.profileId,
  }),
}));

// Stable identities: useSettingsForm's sync effect depends on the settings
// object and keys array (pages memoize keys), so fresh objects per render
// would loop forever.
const KEYS = ["branding.server_name", "database.max_connections"];
const settingsData = { "branding.server_name": "Silo", "database.max_connections": "20" };
const sensitiveData = { configured: [] as string[], managed_by_env: [] };

vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({
    data: snapshot.loaded ? (snapshot.values ?? settingsData) : undefined,
    isLoading: false,
  }),
  useAdminSensitiveStatus: () => ({ data: sensitiveData }),
  useUpdateServerSettings: (baseline: Record<string, string> | undefined) => {
    saveBaseline.current = baseline;
    return { mutateAsync, isPending: false };
  },
}));

afterEach(() => {
  cleanup();
  mutateAsync.mockReset();
  markDone.mockReset();
  snapshot.loaded = true;
  snapshot.values = undefined;
  authority.profileId = "profile-a";
  sensitiveData.configured = [];
});

describe("useSettingsForm save()", () => {
  it("rejects saving before a settings snapshot has loaded", async () => {
    snapshot.loaded = false;
    const { result } = renderHook(() => useSettingsForm({ keys: KEYS }));
    act(() => result.current.setValue("branding.server_name", "Casa"));

    await act(async () => {
      await expect(result.current.save()).rejects.toThrow("Reload settings before saving.");
    });

    expect(mutateAsync).not.toHaveBeenCalled();
    expect(result.current.dirtyCount).toBe(1);
  });

  it("keeps a setup wizard step open, edits included, when its save fails", async () => {
    mutateAsync.mockRejectedValue(new Error("412 precondition failed"));
    const { result } = renderHook(() => {
      const form = useSettingsForm({ keys: KEYS });
      return { form, step: useStepSubmit("server", form, "Save failed") };
    });
    act(() => result.current.form.setValue("branding.server_name", "Casa"));
    await act(async () => {
      await result.current.step.handleSubmit({ preventDefault() {} } as Parameters<
        typeof result.current.step.handleSubmit
      >[0]);
    });
    expect(markDone).not.toHaveBeenCalled();
    expect(result.current.form.dirtyCount).toBe(1);
  });

  it("clears staged secrets when the acting profile changes", () => {
    const { result, rerender } = renderHook(() =>
      useSettingsForm({ keys: ["email.smtp_password"] }),
    );
    act(() => result.current.setValue("email.smtp_password", "draft-secret"));
    expect(result.current.dirtyCount).toBe(1);
    authority.profileId = "profile-b";
    rerender();
    expect(result.current.getValue("email.smtp_password")).toBe("");
    expect(result.current.dirtyCount).toBe(0);
    expect(result.current.restartRequired).toBe(false);
  });

  it("erases a sensitive draft after the server omits it from the response", async () => {
    mutateAsync.mockResolvedValue({ values: {}, restart_required: false });
    const { result } = renderHook(() => useSettingsForm({ keys: ["email.smtp_password"] }));

    act(() => {
      result.current.setValue("email.smtp_password", "temporary-secret");
    });
    await act(async () => {
      await result.current.save();
    });

    expect(result.current.getValue("email.smtp_password")).toBe("");
    expect(result.current.dirtyCount).toBe(0);
  });

  it("preserves edits made while a save is in flight", async () => {
    let resolveMutation:
      | ((value: { values: Record<string, string>; restart_required: boolean }) => void)
      | undefined;
    mutateAsync.mockReturnValue(
      new Promise((resolve) => {
        resolveMutation = resolve;
      }),
    );
    const { result } = renderHook(() => useSettingsForm({ keys: KEYS }));

    act(() => {
      result.current.setValue("branding.server_name", "Casa");
    });
    let savePromise: Promise<void> | undefined;
    act(() => {
      savePromise = result.current.save();
    });
    act(() => {
      result.current.setValue("branding.server_name", "Villa");
    });
    await act(async () => {
      resolveMutation?.({
        values: { "branding.server_name": "Casa" },
        restart_required: false,
      });
      await savePromise;
    });

    expect(result.current.getValue("branding.server_name")).toBe("Villa");
    expect(result.current.dirtyCount).toBe(1);
  });
});

describe("useSettingsForm unsaved-changes guard", () => {
  it("releases an edit changed back to its saved value, but not a staged secret clear", () => {
    sensitiveData.configured = ["email.smtp_password"];
    const registry = renderHook(() => useHasUnsavedChanges());
    const form = renderHook(() =>
      useSettingsForm({
        keys: [
          "branding.server_name",
          "email.smtp_password",
          "s3.public_read_endpoint",
          "s3.public_token_secret",
        ],
      }),
    );

    act(() => {
      form.result.current.setValue("branding.server_name", "Casa");
    });
    act(() => {
      form.result.current.setValue("branding.server_name", "Silo");
    });
    expect(form.result.current.dirtyCount).toBe(0);
    expect(registry.result.current).toBe(false);

    // The snapshot leaves out a setting with nothing saved, secret or not, so
    // emptying what was typed into one gets it back to its saved state.
    for (const key of ["s3.public_read_endpoint", "s3.public_token_secret"]) {
      act(() => {
        form.result.current.setValue(key, "typed");
      });
      act(() => {
        form.result.current.setValue(key, "");
      });
    }
    expect(form.result.current.dirtyCount).toBe(0);
    expect(registry.result.current).toBe(false);

    // It leaves out a set secret too, and emptying that is a clear to save.
    act(() => {
      form.result.current.setValue("email.smtp_password", "");
    });
    expect(form.result.current.isClearStaged("email.smtp_password")).toBe(true);
    expect(registry.result.current).toBe(true);
  });
});

describe("useSettingsForm apply()", () => {
  it("guards the save bar's next save with the snapshot its own write left, keeping staged edits", async () => {
    const before = { "branding.server_name": "Silo", "auth.app_key_sign_in": "true" };
    snapshot.values = before;
    const form = renderHook(() => useSettingsForm({ keys: ["branding.server_name"] }));
    act(() => {
      form.result.current.setValue("branding.server_name", "Casa");
    });
    expect(saveBaseline.current).toBe(before);

    // A switch that applies when pressed writes its key alone.
    const after = { "branding.server_name": "Silo", "auth.app_key_sign_in": "false" };
    mutateAsync.mockResolvedValue({
      values: after,
      restart_required: false,
      settingsSnapshot: after,
    });
    // The write's own refetch lands before apply() returns; nothing else
    // renders the page afterwards, so apply() itself must.
    snapshot.values = after;
    await act(async () => {
      await form.result.current.apply({ "auth.app_key_sign_in": "false" });
    });
    expect(mutateAsync).toHaveBeenCalledWith({ "auth.app_key_sign_in": "false" }, { quiet: true });

    // The staged edit stays, and its save carries the new validator rather
    // than the one the switch's write made stale (a 412).
    expect(form.result.current.dirtyKeys).toEqual(["branding.server_name"]);
    expect(form.result.current.getValue("branding.server_name")).toBe("Casa");
    expect(saveBaseline.current).toBe(after);
  });
});
