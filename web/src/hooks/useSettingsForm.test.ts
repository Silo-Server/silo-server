// @vitest-environment jsdom

import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { useHasUnsavedChanges } from "./useUnsavedChanges";
import { useSettingsForm } from "./useSettingsForm";
import { useStepSubmit } from "@/pages/setup-wizard/useStep";

const { mutateAsync, markDone, snapshot, authority, saveBaseline } = vi.hoisted(() => ({
  mutateAsync: vi.fn(),
  // The snapshot the next save is guarded against.
  saveBaseline: { current: undefined as Record<string, string> | undefined },
  markDone: vi.fn(),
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
  it("hydrates an account's persisted model and effort while retaining unrelated drafts and their guard", async () => {
    snapshot.values = {
      "ai.chat_model": "a-model",
      "ai.reasoning_effort": "high",
      "branding.server_name": "Silo",
    };
    const { result, rerender } = renderHook(() =>
      useSettingsForm({ keys: ["ai.chat_model", "ai.reasoning_effort", "branding.server_name"] }),
    );
    act(() => result.current.setValue("branding.server_name", "Casa"));
    snapshot.values = {
      "ai.chat_model": "b-model",
      "ai.reasoning_effort": "",
      "branding.server_name": "Silo",
    };
    rerender();
    expect(result.current.getValue("ai.chat_model")).toBe("b-model");
    expect(result.current.getValue("ai.reasoning_effort")).toBe("");
    expect(result.current.getValue("branding.server_name")).toBe("Casa");
    expect(result.current.dirtyKeys).toEqual(["branding.server_name"]);
    const conflict = new Error("412 precondition failed");
    mutateAsync.mockRejectedValue(conflict);
    await act(async () => {
      await expect(result.current.save()).rejects.toBe(conflict);
    });
    expect(result.current.getValue("branding.server_name")).toBe("Casa");
    expect(result.current.dirtyKeys).toEqual(["branding.server_name"]);
  });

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

  it.each([false, true])(
    "advances the wizard only after a successful save (failure=%s)",
    async (failure) => {
      if (failure) mutateAsync.mockRejectedValue(new Error("412 precondition failed"));
      else
        mutateAsync.mockResolvedValue({
          values: { "branding.server_name": "Casa" },
          restart_required: false,
        });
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

      if (failure) expect(markDone).not.toHaveBeenCalled();
      else expect(markDone).toHaveBeenCalledWith("server");
      expect(result.current.form.dirtyCount).toBe(failure ? 1 : 0);
    },
  );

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

  it("can save selected dirty keys without clearing the remaining draft", async () => {
    mutateAsync.mockResolvedValue({
      values: { "branding.server_name": "Casa" },
      restart_required: false,
    });
    const { result } = renderHook(() => useSettingsForm({ keys: KEYS }));

    act(() => {
      result.current.setValue("branding.server_name", "Casa");
      result.current.setValue("database.max_connections", "40");
    });
    await act(async () => {
      await result.current.save(["branding.server_name"]);
    });

    expect(mutateAsync).toHaveBeenCalledWith({ "branding.server_name": "Casa" });
    expect(result.current.getValue("database.max_connections")).toBe("40");
    expect(result.current.dirtyKeys).toEqual(["database.max_connections"]);
  });

  it("adopts canonical server values after save", async () => {
    mutateAsync.mockResolvedValue({
      values: { "database.max_connections": "40" },
      restart_required: true,
    });
    const { result } = renderHook(() => useSettingsForm({ keys: KEYS }));

    act(() => {
      result.current.setValue("database.max_connections", " 40 ");
    });
    await act(async () => {
      await result.current.save();
    });

    expect(result.current.getValue("database.max_connections")).toBe("40");
    expect(result.current.dirtyCount).toBe(0);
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

  it("keeps a change back to the old value staged while that save is in flight", async () => {
    let resolveMutation:
      | ((value: { values: Record<string, string>; restart_required: boolean }) => void)
      | undefined;
    mutateAsync.mockReturnValue(
      new Promise((resolve) => {
        resolveMutation = resolve;
      }),
    );
    const { result } = renderHook(() => useSettingsForm({ keys: KEYS }));

    act(() => result.current.setValue("branding.server_name", "Casa"));
    let savePromise: Promise<void> | undefined;
    act(() => {
      savePromise = result.current.save();
    });
    act(() => result.current.setValue("branding.server_name", "Silo"));
    await act(async () => {
      resolveMutation?.({ values: { "branding.server_name": "Casa" }, restart_required: false });
      await savePromise;
    });

    expect(result.current.getValue("branding.server_name")).toBe("Silo");
    expect(result.current.dirtyKeys).toEqual(["branding.server_name"]);
  });

  it("compares with the saved value only once the snapshot after a save arrives", async () => {
    mutateAsync.mockResolvedValue({
      values: { "branding.server_name": "Casa" },
      restart_required: false,
    });
    const { result, rerender } = renderHook(() => useSettingsForm({ keys: KEYS }));

    act(() => result.current.setValue("branding.server_name", "Casa"));
    await act(async () => {
      await result.current.save();
    });
    // The snapshot still says "Silo", but the server now holds "Casa".
    act(() => result.current.setValue("branding.server_name", "Silo"));
    expect(result.current.dirtyKeys).toEqual(["branding.server_name"]);

    snapshot.values = { ...settingsData, "branding.server_name": "Casa" };
    rerender();
    act(() => result.current.setValue("branding.server_name", "Villa"));
    act(() => result.current.setValue("branding.server_name", "Casa"));
    expect(result.current.dirtyCount).toBe(0);
  });

  it("flags a restart when any saved key requires one, and keeps it flagged", async () => {
    mutateAsync.mockImplementation((values: Record<string, string>) =>
      Promise.resolve({
        values,
        restart_required: "database.max_connections" in values,
      }),
    );

    const { result } = renderHook(() => useSettingsForm({ keys: KEYS }));

    act(() => {
      result.current.setValue("branding.server_name", "Casa");
      result.current.setValue("database.max_connections", "40");
    });
    await act(async () => {
      await result.current.save();
    });
    expect(result.current.restartRequired).toBe(true);

    // A later save of a live-applied key must not clear the pending restart.
    act(() => {
      result.current.setValue("branding.server_name", "Villa");
    });
    await act(async () => {
      await result.current.save();
    });
    expect(result.current.restartRequired).toBe(true);
  });
});

describe("useSettingsForm isClearStaged()", () => {
  it("separates a staged clear from an untouched or replaced value", () => {
    const { result } = renderHook(() => useSettingsForm({ keys: KEYS }));

    // An untouched empty key is not a clear: nothing would be written.
    expect(result.current.isClearStaged("email.smtp_password")).toBe(false);

    act(() => {
      result.current.setValue("branding.server_name", "");
    });
    expect(result.current.isClearStaged("branding.server_name")).toBe(true);

    act(() => {
      result.current.setValue("branding.server_name", "Casa");
    });
    expect(result.current.isClearStaged("branding.server_name")).toBe(false);

    act(() => {
      result.current.resetValue("branding.server_name");
    });
    expect(result.current.isClearStaged("branding.server_name")).toBe(false);
  });
});

describe("useSettingsForm unsaved-changes guard", () => {
  // What `UnsavedChangesGuard` reads to block in-app navigation. The hook keeps
  // no router dependency of its own; it only reports.
  it("publishes staged edits to the shared unsaved-changes registry", () => {
    const registry = renderHook(() => useHasUnsavedChanges());
    const form = renderHook(() => useSettingsForm({ keys: KEYS }));

    expect(registry.result.current).toBe(false);

    act(() => {
      form.result.current.setValue("branding.server_name", "Casa");
    });
    expect(registry.result.current).toBe(true);

    act(() => {
      form.result.current.discard();
    });
    expect(registry.result.current).toBe(false);
  });

  it("guards the next save with the current snapshot after an edit is undone in place", () => {
    const before = { "branding.server_name": "Silo" };
    snapshot.values = before;
    const form = renderHook(() =>
      useSettingsForm({ keys: ["branding.server_name", "branding.accent_color"] }),
    );

    // The Default accent with none saved: nothing to stage.
    act(() => {
      form.result.current.setValue("branding.accent_color", "");
    });
    expect(form.result.current.dirtyCount).toBe(0);

    // Another write (a branding upload) moves the settings on.
    const after = { "branding.server_name": "Silo", "branding.logo_ref": "logo" };
    snapshot.values = after;
    form.rerender();
    act(() => {
      form.result.current.setValue("branding.server_name", "Casa");
    });

    expect(saveBaseline.current).toBe(after);
  });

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
