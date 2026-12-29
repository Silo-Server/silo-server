import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";

import type { HWAccelInfo } from "@/hooks/queries/admin/system";
import { useSettingsForm } from "@/hooks/useSettingsForm";

import { PlaybackScreen } from "./PlaybackScreen";
import { QUESTION_KEYS } from "./questionKeys";

const server = vi.hoisted(() => ({
  settings: {} as Record<string, string>,
  hardware: undefined as unknown,
}));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: server.settings, isLoading: false, refetch: vi.fn() }),
  useAdminSensitiveStatus: () => ({ data: { configured: [], managed_by_env: [] } }),
  useUpdateServerSettings: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/queries/admin/system", () => ({
  useHWAccelDetection: (enabled: boolean) => ({
    data: enabled ? server.hardware : undefined,
    isError: false,
    refetch: vi.fn(),
  }),
}));
vi.mock("./SetupFrame", async (original) => ({
  ...(await original<typeof import("./SetupFrame")>()),
  SetupPage: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
}));

const FRESH = {
  "playback.hw_accel": "auto",
  "playback.transcode_enabled": "true",
  allow_4k_transcode: "true",
  "markers.mode": "both",
  "download.enabled": "false",
  "download.transcode_enabled": "false",
};

const NO_CARD: HWAccelInfo = {
  resolved: "none",
  source: "local",
  render_devices: [],
  intel_detected: false,
  detected_backends: [],
};
const NVIDIA = { vendor: "nvidia", pci_address: "0000:01:00.0" };
const WORKING: HWAccelInfo = {
  ...NO_CARD,
  resolved: "nvenc",
  detected_backends: [{ backend: "nvenc", verified: true }],
  host_gpus: [{ ...NVIDIA, access: "available" }],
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
const onUnanswered = vi.fn();

/** The screen on its real form, with what it would save written out. */
function Screen() {
  const form = useSettingsForm({ keys: QUESTION_KEYS });
  const staged = Object.fromEntries(form.dirtyKeys.map((key) => [key, form.getValue(key)]));
  return (
    <>
      <PlaybackScreen
        form={form}
        shown
        onBack={() => {}}
        onDone={onDone}
        onUnanswered={onUnanswered}
      />
      <output data-testid="staged">{JSON.stringify(staged)}</output>
    </>
  );
}

const staged = () =>
  JSON.parse(screen.getByTestId("staged").textContent!) as Record<string, string>;
const press = (name: string) => userEvent.click(screen.getByRole("button", { name }));

beforeEach(() => {
  onDone.mockReset();
  server.settings = FRESH;
  server.hardware = NO_CARD;
});

it("asks about 4K unless a card passed its test", async () => {
  const { rerender } = render(<Screen />);
  await press("Continue");
  expect(onDone).not.toHaveBeenCalled();
  expect(screen.getByRole("alert").textContent).toBe("Choose whether Silo can convert 4K video.");

  // The card is handed over while the page waits.
  server.hardware = WORKING;
  rerender(<Screen />);
  expect(screen.queryByRole("alert")).toBeNull();
  await press("Continue");
  expect(onDone).toHaveBeenCalled();
  expect(staged()).toEqual({});
});

it("keeps a no to 4K when a card turns up", async () => {
  const { rerender } = render(<Screen />);
  await userEvent.click(screen.getByRole("radio", { name: "Don’t allow" }));
  server.hardware = WORKING;
  rerender(<Screen />);
  await press("Continue");
  expect(staged()).toEqual({ allow_4k_transcode: "false" });
});

it("turns converted copies on and off with downloads", async () => {
  render(<Screen />);
  const downloads = screen.getByRole("switch", { name: "Allow downloads" });
  await userEvent.click(downloads);
  expect(staged()).toEqual({ "download.enabled": "true", "download.transcode_enabled": "true" });
  await userEvent.click(downloads);
  expect(staged()).toEqual({});
});

it("asks about 4K for downloads when playback doesn't convert", async () => {
  server.settings = { ...FRESH, "playback.transcode_enabled": "false" };
  render(<Screen />);
  expect(screen.queryByRole("radio", { name: "Allow" })).toBeNull();
  expect(onUnanswered).toHaveBeenLastCalledWith(false);
  await userEvent.click(screen.getByRole("switch", { name: "Allow downloads" }));
  expect(onUnanswered).toHaveBeenLastCalledWith(true);
  await press("Continue");
  expect(onDone).not.toHaveBeenCalled();
  expect(screen.getByRole("alert").textContent).toBe("Choose whether Silo can convert 4K video.");
});

it("turns off only the online lookups for intros and credits", async () => {
  render(<Screen />);
  await userEvent.click(screen.getByRole("switch", { name: "Skip intros and credits" }));
  expect(staged()).toEqual({ "markers.mode": "local" });
});
