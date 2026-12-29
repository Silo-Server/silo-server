import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { beforeEach, expect, it, vi } from "vitest";

import NotificationsAdminSettings from "./NotificationsAdminSettings";

const ALLOW_PRIVATE = "notifications.webhooks.allow_private_destinations";

const server = vi.hoisted(() => ({
  settings: {} as Record<string, string>,
  channels: undefined as unknown[] | undefined,
  channelsFailed: false,
}));

vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: server.settings, isLoading: false, isError: false }),
  useAdminSensitiveStatus: () => ({ data: { configured: [] } }),
  useUpdateServerSettings: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useAdminRestartKeys: () => ({ data: undefined }),
}));

vi.mock("@/hooks/queries/admin/serverNotificationChannels", () => ({
  useServerNotificationChannels: () => ({
    data: server.channels,
    isError: server.channelsFailed,
  }),
}));

const channel = (name: string, url_host: string, extra: object = {}) => ({
  id: name,
  name,
  url_host,
  type: "generic",
  enabled: true,
  disabled_reason: null,
  ...extra,
});

async function turnPrivateAddressesOff() {
  const user = userEvent.setup();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <NotificationsAdminSettings />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  const toggle = screen.getByRole("switch", { name: "Allow webhooks to private addresses" });
  await user.click(toggle);
  return { user, toggle };
}

beforeEach(() => {
  server.settings = { [ALLOW_PRIVATE]: "true" };
  server.channels = [];
  server.channelsFailed = false;
});

it("names the server channels that stop, until the switch is turned back on", async () => {
  server.channels = [
    channel("Lan", "::1"),
    channel("Named", "nas.example.com"),
    channel("Public", "8.8.8.8"),
    channel("Off", "10.0.0.2", { enabled: false }),
    channel("Failed", "10.0.0.3", { disabled_reason: "Deliveries failed" }),
    channel("Chat", "discord.com", { type: "discord" }),
  ];
  const { user, toggle } = await turnPrivateAddressesOff();

  // Each line is matched whole, so a channel that keeps posting would break it.
  screen.getByText(
    "Server channels that will stop posting: Lan. This happens even if personal webhooks are off.",
  );
  screen.getByText(
    "Server channels that will stop posting if their host has a private address: Named.",
  );

  await user.click(toggle);
  expect(screen.queryByText(/will stop/)).toBeNull();
});

it("warns about personal webhooks when no server channel is affected", async () => {
  server.settings["notifications.webhooks_enabled"] = "true";
  await turnPrivateAddressesOff();
  screen.getByText("Personal webhooks to private addresses will stop.");
});

it("warns in general when the channel list could not be refreshed", async () => {
  // A failed refresh keeps the last list, which may miss a newer channel.
  server.channelsFailed = true;
  await turnPrivateAddressesOff();
  screen.getByText("Server channels with a private address will stop posting.");
});
