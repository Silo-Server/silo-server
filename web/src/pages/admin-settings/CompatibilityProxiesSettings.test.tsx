import { render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import CompatibilityProxiesSettings from "./CompatibilityProxiesSettings";

const values: Record<string, string> = { "jellyfin_compat.enabled": "true" };
vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: () => ({
    dirtyKeys: [],
    dirtyCount: 0,
    getValue: (key: string) => values[key] ?? "",
    getPersistedValue: (key: string) => values[key] ?? "",
    isDirty: () => false,
    envVar: () => undefined,
  }),
}));
vi.mock("@/hooks/useRestartKeys", () => ({ useRestartKeys: () => ({ has: () => false }) }));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useJellyfinCompatStatus: () => ({ data: { enabled: true, api_state: "enabled" } }),
  useInstallJellyfinCompatWeb: () => ({}),
  useRemoveJellyfinCompatWeb: () => ({}),
  useUpdateJellyfinCompatSettings: () => ({}),
}));

it.each(["https://media.example.org:80960", "http://192.168.1.20:0", "http://*:8096"])(
  "warns about the saved address %s, which can never work",
  (address) => {
    values["jellyfin_compat.public_url"] = address;
    render(<CompatibilityProxiesSettings />);
    expect(screen.getByText(/Invalid address/)).toBeInTheDocument();
  },
);
