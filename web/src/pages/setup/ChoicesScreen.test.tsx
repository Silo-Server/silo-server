import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";

import { useSettingsForm } from "@/hooks/useSettingsForm";

import { ChoicesScreen } from "./ChoicesScreen";
import { QUESTION_KEYS } from "./questionKeys";
import * as webAddress from "./webAddress";

const stored = vi.hoisted(() => ({ current: {} as Record<string, string> }));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: stored.current, isLoading: false, refetch: vi.fn() }),
  useAdminSensitiveStatus: () => ({ data: { configured: [], managed_by_env: [] } }),
  useUpdateServerSettings: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));
vi.mock("./SetupFrame", async (original) => ({
  ...(await original<typeof import("./SetupFrame")>()),
  SetupPage: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
}));

const FRESH = {
  "branding.server_name": "Silo",
  "server.public_url": "",
  "server.local_url": "",
  "jellyfin_compat.enabled": "true",
  "jellyfin_compat.web_enabled": "true",
  "notifications.apple_push_delivery_enabled": "true",
  "notifications.android_push_delivery_enabled": "true",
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

const onDone = vi.fn();

/** The screen on its real form, with what it would save written out. */
function Screen() {
  const form = useSettingsForm({ keys: QUESTION_KEYS });
  const staged = Object.fromEntries(form.dirtyKeys.map((key) => [key, form.getValue(key)]));
  return (
    <>
      <ChoicesScreen form={form} onBack={() => {}} onDone={onDone} />
      <output>{JSON.stringify(staged)}</output>
    </>
  );
}

const staged = () => JSON.parse(screen.getByRole("status").textContent!) as Record<string, string>;
const press = (name: string) => userEvent.click(screen.getByRole("button", { name }));

beforeEach(() => {
  onDone.mockReset();
  stored.current = FRESH;
});

const push = () => screen.getByRole("switch", { name: "Enable Push Notifications" });

it("leaves push notifications on until someone turns them off", async () => {
  render(<Screen />);
  expect(push()).toBeChecked();
  await userEvent.click(push());
  await press("Continue");
  expect(onDone).toHaveBeenCalled();
  expect(staged()).toEqual({
    "notifications.apple_push_delivery_enabled": "false",
    "notifications.android_push_delivery_enabled": "false",
  });
});

it("changes only what was asked, and keeps platforms that differ on push", async () => {
  stored.current = { ...FRESH, "notifications.android_push_delivery_enabled": "false" };
  render(<Screen />);
  await userEvent.click(screen.getByRole("switch", { name: "Allow Jellyfin apps to connect" }));
  // Off and on again is no change.
  await userEvent.click(push());
  await userEvent.click(push());
  await press("Continue");
  expect(onDone).toHaveBeenCalled();
  expect(staged()).toEqual({
    "jellyfin_compat.enabled": "false",
    "jellyfin_compat.web_enabled": "false",
  });
});

it("normalizes a local network address and refuses one with a path", async () => {
  render(<Screen />);
  const localInput = screen.getByLabelText("Local network address");
  await userEvent.type(localInput, "192.168.1.20:8090/silo");
  await press("Continue");
  expect(onDone).not.toHaveBeenCalled();
  expect(screen.getByRole("alert").textContent).toBe(
    "Enter a full address such as http://192.168.1.20:8080, with no path.",
  );

  await userEvent.clear(localInput);
  await userEvent.type(localInput, "192.168.1.20:8090/");
  await press("Continue");
  expect(onDone).toHaveBeenCalled();
  expect(staged()).toEqual({ "server.local_url": "http://192.168.1.20:8090" });
});

it("offers the current LAN origin as a one-click local network address", async () => {
  const spy = vi.spyOn(webAddress, "currentLocation").mockReturnValue({
    protocol: "http:",
    hostname: "192.168.1.20",
    port: "8090",
    origin: "http://192.168.1.20:8090",
  });
  try {
    render(<Screen />);
    await press("Use http://192.168.1.20:8090");
    await press("Continue");
    expect(onDone).toHaveBeenCalled();
    expect(staged()).toEqual({ "server.local_url": "http://192.168.1.20:8090" });
  } finally {
    spy.mockRestore();
  }
});
