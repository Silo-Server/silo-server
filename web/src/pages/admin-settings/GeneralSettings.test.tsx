// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";

import GeneralSettings from "./GeneralSettings";

const { save, peers } = vi.hoisted(() => ({ save: vi.fn(), peers: vi.fn() }));
let managedByEnv: Record<string, string> | undefined;
const data = { "redis.db": "0" };
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data }),
  useAdminSensitiveStatus: () => ({
    data: {
      configured: ["redis.url"],
      managed_by_env: Object.keys(managedByEnv ?? {}),
      managed_by_env_vars: managedByEnv,
    },
  }),
  useAdminRestartKeys: () => ({}),
  useCheckAdminSettingsConnection: () => ({}),
  useUpdateServerSettings: () => ({ mutateAsync: save }),
  readRedisPeers: peers,
}));

afterEach(() => {
  cleanup();
  managedByEnv = undefined;
  vi.resetAllMocks();
});

it("keeps the Redis draft on cancel and checks again before saving", async () => {
  const user = userEvent.setup();
  peers.mockResolvedValue({ servers: false, proxies: true });
  save.mockResolvedValue({ values: {} });
  render(<GeneralSettings />);
  await user.click(screen.getByRole("switch", { name: /Use Redis/ }));
  const submit = screen.getByRole("button", { name: "Save" });
  await user.click(submit);
  const dialog = await screen.findByRole("alertdialog");
  expect(save).not.toHaveBeenCalled();
  await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
  expect(save).not.toHaveBeenCalled();
  await user.click(submit);
  await user.click(
    within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Save" }),
  );
  await waitFor(() =>
    expect(save).toHaveBeenCalledWith(expect.objectContaining({ "redis.url": "" })),
  );
  expect(peers).toHaveBeenCalledTimes(2);
});

it("saves a move to another Redis directly when only a proxy is running", async () => {
  const user = userEvent.setup();
  peers.mockResolvedValue({ servers: false, proxies: true });
  save.mockResolvedValue({ values: {} });
  render(<GeneralSettings />);
  await user.type(screen.getByLabelText(/Database number/), "1");
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(save).toHaveBeenCalledTimes(1));
  expect(peers).toHaveBeenCalledTimes(1);
});

it("asks before moving to another Redis while another server runs", async () => {
  const user = userEvent.setup();
  peers.mockResolvedValue({ servers: true, proxies: false });
  render(<GeneralSettings />);
  await user.type(screen.getByLabelText(/Connection URL/), "redis://example.invalid");
  await user.click(screen.getByRole("button", { name: "Save" }));
  expect((await screen.findByRole("alertdialog")).textContent).toMatch(/different Redis/);
  expect(save).not.toHaveBeenCalled();
});

it("turns Redis off without asking when the check fails", async () => {
  const user = userEvent.setup();
  peers.mockRejectedValue(new Error("unavailable"));
  save.mockResolvedValue({ values: {} });
  render(<GeneralSettings />);
  await user.click(screen.getByRole("switch", { name: /Use Redis/ }));
  await user.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() =>
    expect(save).toHaveBeenCalledWith(expect.objectContaining({ "redis.url": "" })),
  );
});

it("skips the warning when REDIS_URL takes over a pending database reset", async () => {
  const user = userEvent.setup();
  peers.mockResolvedValue({ servers: true, proxies: false });
  save.mockResolvedValue({ values: {} });
  const page = render(<GeneralSettings />);
  await user.clear(screen.getByLabelText(/Database number/));
  managedByEnv = { "redis.url": "REDIS_URL", "redis.db": "REDIS_URL" };
  page.rerender(<GeneralSettings />);
  await user.click(screen.getByRole("button", { name: "Save" }));
  expect(peers).not.toHaveBeenCalled();
  expect(save).toHaveBeenCalledWith({ "redis.db": "" });
});
