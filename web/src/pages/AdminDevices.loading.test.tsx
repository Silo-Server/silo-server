import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setRefreshToken } from "@/api/client";
import AdminDevices from "./AdminDevices";

const device = {
  device_id: "tv",
  device_name: "Living Room TV",
  device_platform: "tvOS",
  override_count: 7,
  last_updated: "2026-12-01T00:00:00Z",
  profiles: [],
};
const summary = {
  accounts: 2,
  devices: 2,
  profiles: 0,
  flagged_devices: 1,
  hdr_capable: 1,
  override_counts: [
    { overrides: 7, devices: 1 },
    { overrides: 0, devices: 1 },
  ],
  platform_kinds: [
    { kind: "mobile", devices: 1, median_overrides: 0 },
    { kind: "tv", devices: 1, median_overrides: 7 },
  ],
  activity: { day: 0, week: 0, month: 2, older: 0, unknown: 0 },
};
const account = (id: string, username: string, overrides: number) => ({
  user_id: id,
  username,
  email: "",
  device_count: 1,
  profile_count: 0,
  override_count: overrides,
  flagged_count: overrides > 0 ? 1 : 0,
});

let requests: string[];
let accountsStatus: number;

beforeEach(() => {
  setAccessToken("test-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
  requests = [];
  accountsStatus = 200;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(
        String(input instanceof Request ? input.url : input),
        window.location.origin,
      );
      const path = url.pathname.replace("/api/v2/admin", "");
      requests.push(path);
      const page = { has_more: false };
      const bodies: Record<string, unknown> = {
        "/devices/accounts": {
          items: [account("1", "alex", 7), account("2", "bailey", 0)],
          page,
          summary,
        },
        "/users/1/devices": { items: [{ ...device, last_seen_at: null }], page },
        "/devices": {
          items: [
            { ...device, user_id: "1", username: "alex", email: "", profile_count: 0 },
            {
              ...device,
              user_id: "2",
              username: "bailey",
              email: "",
              profile_count: 0,
              device_id: "phone",
              device_name: "Pixel",
              device_platform: "android",
              override_count: 0,
            },
          ],
          page,
        },
      };
      const status = path === "/devices/accounts" ? accountsStatus : 200;
      return new Response(JSON.stringify(bodies[path] ?? {}), {
        status,
        headers: { "Content-Type": "application/json" },
      });
    }),
  );
});
afterEach(() => vi.unstubAllGlobals());

function renderPage() {
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <MemoryRouter initialEntries={["/admin/devices"]}>
        <AdminDevices />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

// Loading every device made the page slow to open on a large server.
it("loads a user's devices when opened, and every device only for a search", async () => {
  const user = userEvent.setup();
  renderPage();

  await user.click(await screen.findByRole("button", { name: "alex" }));
  const row = await screen.findByRole("link", { name: /Living Room TV/ });
  expect(row).toHaveAttribute("href", "/admin/devices/1/tv");
  expect(requests).toEqual(["/devices/accounts", "/users/1/devices"]);

  await user.type(screen.getByRole("textbox"), "pixel");
  expect(await screen.findByRole("link", { name: /Pixel/ })).toBeVisible();
  expect(screen.queryByRole("link", { name: /Living Room TV/ })).not.toBeInTheDocument();
  expect(requests.filter((path) => path === "/devices")).toHaveLength(1);
});

it("falls back to the full list when the users can't be read", async () => {
  accountsStatus = 500;
  renderPage();

  expect(await screen.findByRole("button", { name: "bailey" })).toBeVisible();
  await waitFor(() => expect(requests).toContain("/devices"));
});
