import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, useLocation } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setRefreshToken } from "@/api/client";
import { DeviceList } from "./DeviceList";

let requests: URLSearchParams[];
let userRequests: URLSearchParams[];
let matchingUsers: number;

const kinds = { tv: 3500, mobile: 0, tablet: 0, desktop: 0, unknown: 0 };

function device(id: string) {
  return {
    user_id: "7",
    username: "Taylor",
    email: "",
    device_id: id,
    device_name: `Device ${id}`,
    device_platform: "tvOS",
    platform_kind: "tv",
    override_count: 0,
    profile_count: 0,
    profiles: [],
    last_updated: "2026-12-01T00:00:00.000Z",
  };
}

function Location() {
  return <p aria-label="URL">{useLocation().search}</p>;
}

function renderList(entry: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <DeviceList />
        <Location />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  setAccessToken("test-admin");
  setRefreshToken(null);
  setProfileId("profile-1");
  requests = [];
  userRequests = [];
  matchingUsers = 40;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input instanceof Request ? input.url : input), "http://test");
      if (url.pathname.endsWith("/accounts")) {
        userRequests.push(url.searchParams);
        return Response.json({
          items: [
            {
              user_id: "7",
              username: "Taylor",
              email: "",
              device_count: 2,
              override_count: 0,
              platform_kinds: { ...kinds, tv: 2 },
              last_updated: "2026-12-01T00:00:00.000Z",
            },
          ],
          page: { has_more: false },
          summary: {
            devices: 3500,
            accounts: 600,
            matching: 900,
            matching_accounts: matchingUsers,
            platform_kinds: kinds,
          },
        });
      }
      requests.push(url.searchParams);
      if (url.searchParams.has("cursor")) {
        // "b" was used again while the list was open, so it arrives twice.
        return Response.json({ items: [device("b"), device("c")], page: { has_more: false } });
      }
      return Response.json({
        items: [device("a"), device("b")],
        page: { has_more: true, next_cursor: "page-2" },
        summary: {
          devices: 3500,
          accounts: 600,
          matching: 3500,
          matching_accounts: 600,
          platform_kinds: kinds,
        },
      });
    }),
  );
});

afterEach(() => vi.unstubAllGlobals());

it("reads one page and leaves the rest until the list is scrolled", async () => {
  const user = userEvent.setup();
  renderList("/admin/devices?view=devices");
  const table = await screen.findByRole("table", { name: "Devices" });
  expect(within(table).getAllByRole("link")).toHaveLength(2);
  expect(screen.getByRole("status")).toHaveTextContent("3500 devices");
  expect(requests).toHaveLength(1);

  // jsdom has no IntersectionObserver, so the button stands in for scrolling.
  await user.click(screen.getByRole("button", { name: "Load more" }));
  await waitFor(() => expect(within(table).getAllByRole("link")).toHaveLength(3));
  expect(requests.map((query) => query.get("cursor"))).toEqual([null, "page-2"]);
});

it("restores the filters from the URL and keeps the others when one changes", async () => {
  const user = userEvent.setup();
  renderList("/admin/devices?view=devices&q=taylor&activity=inactive&overrides=1&sort=username");
  await screen.findByRole("table", { name: "Devices" });
  expect(Object.fromEntries(requests[0]!)).toMatchObject({
    q: "taylor",
    inactive_for_days: "30",
    min_overrides: "1",
    sort: "username",
  });

  await user.click(screen.getByRole("button", { name: /^TV/ }));
  await waitFor(() => expect(requests).toHaveLength(2));
  expect(Object.fromEntries(requests[1]!)).toMatchObject({
    q: "taylor",
    platform_kind: "tv",
    inactive_for_days: "30",
    min_overrides: "1",
    sort: "username",
  });

  const search = screen.getByRole("textbox");
  await user.clear(search);
  await user.type(search, "living room");
  await waitFor(() => expect(screen.getByLabelText("URL")).toHaveTextContent("q=living+room"));
  expect(screen.getByLabelText("URL")).toHaveTextContent("activity=inactive");
  expect(search).toHaveValue("living room");
});

it("lists users first and opens one to the devices the filters select", async () => {
  const user = userEvent.setup();
  renderList("/admin/devices?type=tv&sort=-device_count");
  const row = await screen.findByRole("button", { name: "Taylor" });
  expect(row).toHaveAttribute("aria-expanded", "false");
  expect(Object.fromEntries(userRequests[0]!)).toMatchObject({
    platform_kind: "tv",
    sort: "-device_count",
  });
  // Nobody's devices are read until their row is opened.
  expect(requests).toHaveLength(0);

  await user.click(row);
  expect(await screen.findByRole("link", { name: "Device a" })).toBeVisible();
  expect(Object.fromEntries(requests[0]!)).toMatchObject({ platform_kind: "tv", user_id: "7" });
  // The URL keeps the row open for the way Back from a device.
  expect(screen.getByLabelText("URL")).toHaveTextContent("user=7");
});

it("opens the only user a search finds, and keeps a row as it was left when that changes", async () => {
  matchingUsers = 1;
  const user = userEvent.setup();
  renderList("/admin/devices?q=taylor");
  const row = await screen.findByRole("button", { name: "Taylor" });
  expect(row).toHaveAttribute("aria-expanded", "true");
  await user.click(row);
  expect(row).toHaveAttribute("aria-expanded", "false");
  expect(screen.getByLabelText("URL")).toHaveTextContent("closed=7");
});

it("leaves an opened row open when its user becomes the only match", async () => {
  matchingUsers = 1;
  renderList("/admin/devices?q=taylor&user=7");
  expect(await screen.findByRole("button", { name: "Taylor" })).toHaveAttribute(
    "aria-expanded",
    "true",
  );
});
