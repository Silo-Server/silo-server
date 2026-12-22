import { renderHook } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { useEpisodeSpoilerPrefs } from "./useEpisodeSpoilerPrefs";

type QueryState = { isPending: boolean; isSuccess: boolean; isError: boolean; data?: unknown };

const pending: QueryState = { isPending: true, isSuccess: false, isError: false };
const failed: QueryState = { isPending: false, isSuccess: false, isError: true };
const ok = (data: unknown): QueryState => ({
  isPending: false,
  isSuccess: true,
  isError: false,
  data,
});

const mocks = vi.hoisted(() => ({
  capabilities: undefined as unknown,
  settings: undefined as unknown,
  supported: true,
}));

vi.mock("@/hooks/queries/settingValues", () => ({
  useSettingsCapabilities: () => mocks.capabilities,
  useEffectiveSettings: () => mocks.settings,
  settingsCapabilitiesSupportKey: (data: unknown) => data !== undefined && mocks.supported,
}));

afterEach(() => {
  mocks.supported = true;
});

const unresolved = () => renderHook(() => useEpisodeSpoilerPrefs()).result.current.unresolved;

describe("useEpisodeSpoilerPrefs", () => {
  it("stays unresolved until the settings are read, including when a read fails", () => {
    mocks.capabilities = pending;
    mocks.settings = pending;
    expect(unresolved()).toBe(true);

    mocks.capabilities = failed;
    expect(unresolved()).toBe(true);

    mocks.capabilities = ok({});
    mocks.settings = failed;
    expect(unresolved()).toBe(true);

    mocks.settings = ok({});
    expect(unresolved()).toBe(false);
  });

  it("is resolved when the server is known not to have the settings", () => {
    mocks.capabilities = ok({});
    mocks.settings = pending;
    mocks.supported = false;
    expect(unresolved()).toBe(false);
  });
});
