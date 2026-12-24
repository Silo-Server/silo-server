import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { toast } from "sonner";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { enableWebPush } from "@/lib/webPush";
import HistoryImportSettings from "./HistoryImportSettings";
import NotificationsSettings from "./NotificationsSettings";
import WebhookSyncSettings from "./WebhookSyncSettings";

vi.mock("@/hooks/useAuth", () => {
  const auth = { user: { id: 1, role: "user" } };
  return { useAuth: () => auth, useOptionalAuth: () => auth };
});
vi.mock("@/lib/webPush", () => ({
  webPushSupport: () => "supported",
  currentWebPushSubscription: async () => null,
  enableWebPush: vi.fn(),
  disableWebPush: vi.fn(),
}));

let client: QueryClient;
function renderPage(page: ReactNode, url = "/") {
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[url]}>{page}</MemoryRouter>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
  vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("Failed to fetch")));
});
afterEach(() => {
  cleanup();
  client.clear();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it.each([
  ["webhook sync", <WebhookSyncSettings />, "Failed to finish Plex sign-in"],
  ["history import", <HistoryImportSettings />, "Failed to finish Plex sign-in"],
])("%s names the failed Plex sign-in when plex.tv is unreachable", async (_name, page, text) => {
  renderPage(page, "/?plex_auth=1&plex_pin_id=7&plex_pin_code=code");

  expect(await screen.findByText(text)).toBeTruthy();
  expect(screen.queryByText("Failed to fetch")).toBeNull();
});

function stubNotificationCapabilities() {
  vi.mocked(fetch).mockImplementation(async (input) => {
    if (!String(input).includes("/notifications/capabilities")) {
      throw new TypeError("Failed to fetch");
    }
    return Response.json({
      web_push: { available: true, public_key: "key" },
      webhooks: { available: true, max_per_profile: 10, supported_types: ["discord"] },
      email: { available: false, modes: [] },
      discord: { available: false, modes: [] },
      series: { available: false },
      plugin_destinations: { available: false, max_per_profile: 0 },
    });
  });
}

it("names the failed push setup when the browser refuses, and keeps Silo's own reason", async () => {
  stubNotificationCapabilities();
  const error = vi.spyOn(toast, "error");
  vi.mocked(enableWebPush)
    .mockRejectedValueOnce(new DOMException("Registration failed - push service error"))
    .mockRejectedValueOnce(new Error("Notification permission was not granted"));
  renderPage(<NotificationsSettings />);

  const enable = await screen.findByRole("button", { name: "Enable" });
  fireEvent.click(enable);
  await waitFor(() => expect(error).toHaveBeenLastCalledWith("Failed to enable notifications"));
  await waitFor(() => expect((enable as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(enable);
  await waitFor(() =>
    expect(error).toHaveBeenLastCalledWith("Notification permission was not granted"),
  );
});
