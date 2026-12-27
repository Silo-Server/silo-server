import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";

import { ChoicesScreen } from "./ChoicesScreen";

const { save, stored } = vi.hoisted(() => ({
  save: vi.fn(),
  stored: { current: {} as Record<string, string> },
}));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: stored.current, isLoading: false, refetch: vi.fn() }),
  useAdminSensitiveStatus: () => ({ data: { configured: [], managed_by_env: [] } }),
  useUpdateServerSettings: () => ({ mutateAsync: save, isPending: false }),
}));
vi.mock("./SetupFrame", async (original) => ({
  ...(await original<typeof import("./SetupFrame")>()),
  SetupPage: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
}));

const FRESH = {
  "branding.server_name": "Silo",
  "markers.mode": "both",
  "markers.lazy_playback": "true",
  "markers.online_storage": "stored",
  "markers.share_by_default": "",
  "notifications.apple_push_delivery_enabled": "true",
  "notifications.android_push_delivery_enabled": "true",
  "setup.completed": "false",
};

// Radix switches measure themselves; jsdom has no ResizeObserver.
vi.stubGlobal(
  "ResizeObserver",
  class {
    observe() {}
    unobserve() {}
    disconnect() {}
  },
);

beforeEach(() => {
  save.mockReset().mockResolvedValue({ values: {}, restart_required: false });
  stored.current = FRESH;
});

const finish = () => userEvent.click(screen.getByRole("button", { name: "Finish setup" }));

it("ends setup and records the choices in one request", async () => {
  render(<ChoicesScreen onBack={() => {}} />);
  await userEvent.click(screen.getByRole("switch", { name: "Skip intros and credits" }));
  await userEvent.click(screen.getByRole("switch", { name: "Share skip times with Silo" }));
  await finish();
  await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
  expect(save.mock.calls[0]![0]).toEqual({
    // Only the online lookups go; this server still finds its own.
    "markers.mode": "local",
    "markers.share_by_default": "false",
    "setup.completed": "true",
  });
});

it("keeps a saved no to sharing, and platforms that differ on push", async () => {
  stored.current = {
    ...FRESH,
    "markers.share_by_default": "false",
    "notifications.android_push_delivery_enabled": "false",
  };
  render(<ChoicesScreen onBack={() => {}} />);
  await finish();
  await waitFor(() => expect(save).toHaveBeenCalled());
  expect(save.mock.calls[0]![0]).toEqual({
    "markers.share_by_default": "false",
    "setup.completed": "true",
  });
});
