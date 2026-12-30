import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId } from "@/api/client";

import { LiveTVPlaybackSettings } from "./LiveBufferSetting";

const server = vi.hoisted(() => ({
  capability: {} as Record<string, unknown>,
  settingsRevision: 39,
  effective: {} as Record<string, unknown>,
  writes: [] as unknown[],
}));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(async (operation: string, options: Record<string, unknown> = {}) => {
    if (operation === "GET /api/v2/tv/capabilities") return server.capability;
    if (operation.endsWith("/settings/values/effective"))
      return { items: [server.effective], revision: 39 };
    if (operation.endsWith("/settings/contract/capabilities"))
      return {
        api_version: 1,
        manifest_revision: server.settingsRevision,
        supports_batched_effective: true,
      };
    server.writes.push([operation.split(" ")[0], options.query, options.body]);
    return {};
  }),
}));

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "first" } }),
}));

beforeEach(() => {
  setAccessToken("test");
  setProfileId("first");
  server.writes = [];
  server.settingsRevision = 39;
  server.capability = {
    state: "available",
    allowed: true,
    supported_modes: ["scheduled", "live"],
    live_buffer_default_seconds: 5,
  };
  server.effective = {
    key: "tv.live_buffer_seconds",
    value: 5,
    source: "default",
    definition_revision: 39,
  };
});
afterEach(() => {
  cleanup();
  setProfileId(null);
  setAccessToken(null);
});

const show = () =>
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <LiveTVPlaybackSettings />
    </QueryClientProvider>,
  );

it("follows the server's default by name until the viewer chooses, and saves the choice as a number", async () => {
  show();
  const picker = await screen.findByRole("combobox");
  await waitFor(() => expect(picker).toHaveTextContent("Server default (5 seconds extra)"));
  picker.focus();
  await userEvent.setup().keyboard("1"); // 10 seconds extra, typed in the closed picker.
  await waitFor(() =>
    expect(server.writes).toEqual([["PUT", { scope: "profile" }, { value: 10 }]]),
  );
});

it("goes back to the server's default by taking the stored value away", async () => {
  server.effective = { ...server.effective, value: 0, source: "profile" };
  show();
  const picker = await screen.findByRole("combobox");
  await waitFor(() => expect(picker).toHaveTextContent("Automatic"));
  picker.focus();
  await userEvent.setup().keyboard("Server");
  await waitFor(() => expect(server.writes.length).toBeGreaterThan(0));
  expect(server.writes.map((write) => (write as string[])[0])).not.toContain("PUT");
  expect(server.writes[0]).toEqual(["DELETE", { scope: "profile" }, undefined]);
});

it.each([
  ["by a server that does not know it", { live_buffer_default_seconds: undefined }],
  ["without live channels", { supported_modes: ["scheduled"] }],
])("is not offered %s, which keeps the switch for logos on screen", async (_, change) => {
  Object.assign(server.capability, change);
  server.effective = { key: "tv.on_screen_logos", value: true, source: "default" };
  show();
  const logos = await screen.findByRole("switch", { name: "Channel logos on screen" });
  expect(screen.queryByRole("combobox")).toBeNull();
  await waitFor(() => expect(logos).toBeEnabled());
  await userEvent.setup().click(logos);
  await waitFor(() =>
    expect(server.writes).toEqual([["PUT", { scope: "profile" }, { value: false }]]),
  );
});

it("offers no switch for logos on a server that does not know the setting", async () => {
  server.settingsRevision = 38;
  show();
  expect(await screen.findByRole("combobox")).toBeInTheDocument();
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(screen.queryByRole("switch")).toBeNull();
});

it("offers a profile without Live TV nothing", async () => {
  server.capability.allowed = false;
  const { container } = show();
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(container).toBeEmptyDOMElement();
});
