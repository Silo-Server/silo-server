import { act, renderHook, waitFor } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";

import { useSettingsForm } from "@/hooks/useSettingsForm";

import { useFinishSetup } from "./useFinishSetup";

const { log, restart, server } = vi.hoisted(() => ({
  log: [] as unknown[],
  restart: vi.fn(),
  server: { pending: false, saved: {} as Record<string, string>, failCompletion: false },
}));
const stored = { "branding.server_name": "Silo", "jellyfin_compat.enabled": "true" };
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: stored, isLoading: false, refetch: vi.fn() }),
  useAdminSensitiveStatus: () => ({ data: { configured: [], managed_by_env: [] } }),
  // Neither has loaded yet, so the page itself can't tell a restart is needed.
  useAdminServerStatus: () => ({ data: undefined }),
  useAdminRestartKeys: () => ({ data: undefined }),
  useUpdateServerSettings: () => ({ isPending: false, mutateAsync: vi.fn() }),
  fetchAdminServerStatus: async () => ({
    restart_required: server.pending,
    restart_required_reasons: server.pending ? ["setting:jellyfin_compat.enabled"] : [],
  }),
  useSaveSetupAnswers: () => async (answers: Record<string, string>) => {
    if ("setup.completed" in answers && server.failCompletion) {
      server.failCompletion = false;
      throw new Error("offline");
    }
    const changes = Object.entries(answers).filter(([key, value]) => server.saved[key] !== value);
    if (changes.length > 0) log.push(Object.fromEntries(changes));
    Object.assign(server.saved, answers);
    if (changes.some(([key]) => key === "jellyfin_compat.enabled")) server.pending = true;
    return { restartRequired: false, current: true };
  },
}));
vi.mock("./useSetupRestart", () => ({
  useSetupRestart: () => ({ phase: "idle", restart, stopWaiting: vi.fn() }),
}));

function open() {
  return renderHook(() => {
    const form = useSettingsForm({ keys: Object.keys(stored) });
    return { form, setup: useFinishSetup(form) };
  }).result;
}

const COMPLETED = { "setup.completed": "true" };

beforeEach(() => {
  log.length = 0;
  Object.assign(server, { pending: false, saved: { ...stored }, failCompletion: false });
  restart.mockReset().mockImplementation(async () => {
    log.push("restarted");
    server.pending = false;
    return true;
  });
});

it("saves the choices, then ends setup without a restart nothing needs", async () => {
  const hook = open();
  act(() => hook.current.form.setValue("branding.server_name", "Attic"));
  await act(() => hook.current.setup.finish({ "subtitle_ai.enabled": "true" }));
  expect(log).toEqual([
    { "branding.server_name": "Attic", "subtitle_ai.enabled": "true" },
    COMPLETED,
  ]);
});

it("saves what was changed after a restart that didn't happen", async () => {
  const hook = open();
  act(() => hook.current.form.setValue("jellyfin_compat.enabled", "false"));
  restart.mockImplementationOnce(async () => false);
  await act(() => hook.current.setup.finish({}));
  await waitFor(() => expect(hook.current.setup.restarting).toBe("held"));
  expect(log).toEqual([{ "jellyfin_compat.enabled": "false" }]);

  act(() => hook.current.form.setValue("branding.server_name", "Attic"));
  await act(() => hook.current.setup.finish({}));
  expect(log.slice(1)).toEqual([{ "branding.server_name": "Attic" }, "restarted", COMPLETED]);
});

it("doesn't restart again when only ending setup failed", async () => {
  const hook = open();
  act(() => hook.current.form.setValue("jellyfin_compat.enabled", "false"));
  server.failCompletion = true;
  await act(() => hook.current.setup.finish({}));
  expect(hook.current.setup.error).not.toBeNull();
  await act(() => hook.current.setup.finish({}));
  expect(log).toEqual([{ "jellyfin_compat.enabled": "false" }, "restarted", COMPLETED]);
});
