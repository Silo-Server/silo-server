import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import NotificationsSettings from "./NotificationsSettings";

const state = vi.hoisted(() => ({
  discord: {} as Record<string, unknown>,
  linked: true,
  primary: true,
  setMode: vi.fn(),
  unlink: vi.fn(),
}));

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { is_primary: state.primary } }),
}));
vi.mock("./PluginDestinationsSection", () => ({ PluginDestinationsSection: () => null }));
vi.mock("@/hooks/queries/notificationWebhooks", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/notificationWebhooks")>()),
  useNotificationCapability: () => ({
    data: {
      web_push: { available: false },
      email: { available: false, modes: [] },
      webhooks: { available: false },
      discord: state.discord,
    },
  }),
}));
vi.mock("@/hooks/queries/notifications", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/notifications")>()),
  useNotificationPreferences: () => ({ data: undefined, isLoading: true }),
  useUpdateNotificationPreferences: () => ({ mutate: vi.fn(), isPending: false }),
  useDiscordNotificationPreferences: (enabled: boolean) => ({
    data: enabled ? { linked: state.linked, mode: "daily_digest" } : undefined,
    isLoading: false,
  }),
  useUpdateDiscordNotificationPreferences: () => ({ mutate: state.setMode, isPending: false }),
  useUnlinkDiscord: () => ({ mutate: state.unlink, isPending: false }),
}));

function renderPage() {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <NotificationsSettings />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const linkButton = () => screen.queryByRole("button", { name: "Link Discord" });
const unlinkButton = () => screen.queryByRole("button", { name: "Unlink" });

beforeEach(() => {
  state.linked = true;
  state.primary = true;
  state.setMode.mockReset();
  state.unlink.mockReset();
  state.discord = {
    available: false,
    link_available: false,
    manage_available: true,
    modes: ["daily_digest"],
    digest_hour: 8,
  };
});
afterEach(cleanup);

it("lets a linked account turn Discord off and unlink while linking is unavailable", () => {
  renderPage();
  fireEvent.click(screen.getByRole("switch", { checked: true }));
  expect(state.setMode).toHaveBeenCalledWith({ mode: "off" });
  fireEvent.click(unlinkButton()!);
  expect(state.unlink).toHaveBeenCalled();
});

it("keeps those controls read-only on a secondary profile", () => {
  state.primary = false;
  renderPage();
  expect(unlinkButton()).toHaveProperty("disabled", true);
});

it("offers no Link button the server would refuse", () => {
  state.linked = false;
  state.discord = { ...state.discord, available: true };
  renderPage();
  expect(linkButton()).toBeNull();
});

it("follows available on a server without the newer fields", () => {
  state.linked = false;
  state.discord = { available: true, modes: ["daily_digest"], digest_hour: 8 };
  renderPage();
  expect(linkButton()).not.toBeNull();
});
