import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { onTestFinished, type vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { SETTING_DEFINITIONS, SETTINGS_API_VERSION, type SettingKey } from "@/lib/settingsContract";
import { storage } from "@/utils/storage";

/** One value stored for profile-1, or for its device-1. */
export interface StoredSettingRow {
  key: SettingKey;
  scope: "profile" | "profile_device";
  profileId: string;
  deviceId?: string;
  value: unknown;
}

/** The stored row the key's own resolution order puts first, or its default. */
function effectiveValue(key: SettingKey, rows: readonly StoredSettingRow[]) {
  const { defaultValue, resolutionOrder } = SETTING_DEFINITIONS[key];
  for (const scope of resolutionOrder) {
    const row = rows.find((stored) => stored.key === key && stored.scope === scope);
    if (row) return { value: row.value, source: row.scope };
  }
  return { value: defaultValue, source: "default" };
}

export function createHarness() {
  // Effective reads wait for an active profile; the fake server answers as
  // profile-1, so the harness acts as it until the test ends.
  storage.set(storage.KEYS.PROFILE_ID, "profile-1");
  onTestFinished(() => storage.remove(storage.KEYS.PROFILE_ID));
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client: queryClient }, children);
  return { queryClient, wrapper };
}

/**
 * A server stand-in for one setting key, answering through `v2Mock` (the
 * caller's mock of `v2`). It answers with the stored row the contract's
 * resolution order puts first rather than a canned value, so a profile_device
 * row really does outrank a profile row here. Pass `manifestRevision` to also
 * answer the settings contract capabilities read.
 */
export function fakeSettingsServer(
  v2Mock: ReturnType<typeof vi.fn>,
  key: SettingKey,
  initial: StoredSettingRow[] = [],
  manifestRevision?: number,
) {
  const rows = [...initial];
  v2Mock.mockImplementation(
    (
      operation: string,
      options?: { path?: { key: string }; query?: { scope: string }; body?: { value: unknown } },
    ) => {
      if (
        manifestRevision !== undefined &&
        operation === "GET /api/v2/settings/contract/capabilities"
      ) {
        return Promise.resolve({
          api_version: SETTINGS_API_VERSION,
          manifest_revision: manifestRevision,
          contract_etag: "etag",
          supports_batched_effective: true,
        });
      }
      if (operation === "GET /api/v2/settings/values/effective") {
        return Promise.resolve({
          revision: 1,
          items: [{ key, ...effectiveValue(key, rows), definition_revision: 1 }],
        });
      }
      const scope = options?.query?.scope;
      if (operation === "GET /api/v2/settings/values") {
        return Promise.resolve({
          items: rows
            .filter((row) => row.scope === scope)
            .map((row) => ({ key: row.key, value: row.value, is_set: true })),
        });
      }
      const rowKey = options?.path?.key;
      if (!rowKey || !scope) return Promise.resolve(undefined);
      const index = rows.findIndex((row) => row.key === rowKey && row.scope === scope);
      if (operation.startsWith("DELETE ")) {
        if (index < 0) {
          return Promise.reject(v2Problem(404, "not_found", "No value is set at this scope"));
        }
        rows.splice(index, 1);
        return Promise.resolve(undefined);
      }
      const row: StoredSettingRow = {
        key: rowKey as SettingKey,
        scope: scope as StoredSettingRow["scope"],
        profileId: "profile-1",
        deviceId: scope === "profile_device" ? "device-1" : undefined,
        value: options?.body?.value,
      };
      if (index < 0) rows.push(row);
      else rows[index] = row;
      return Promise.resolve(undefined);
    },
  );
  return rows;
}
