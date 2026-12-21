import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import type { RequestIntegration } from "@/api/types";
import { Dialog, DialogContent } from "@/components/ui/dialog";
import { pluginInstallations } from "./requestsSettings.mockData";
import { RequestServerEditor } from "./RequestServers";

const loadOptions = vi.hoisted(() => vi.fn());
const describeConnection = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/adminRequests", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/adminRequests")>()),
  describeRequestIntegrationV2: describeConnection,
  loadAdminRequestIntegrationOptionsV2: loadOptions,
}));

it("can still save when an admin undoes a draft change before its probe starts", async () => {
  describeConnection.mockResolvedValue({
    display_name: "Desk",
    media_types: ["movie"],
    variants: [{ id: "ticket", label: "Manual order" }],
    suggested_config: {},
  });
  renderEditor();
  await screen.findByText("Manual order");
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Library" } });
  const url = screen.getByLabelText("URL (optional)");
  fireEvent.change(url, { target: { value: "http://other.test" } });
  fireEvent.change(url, { target: { value: "" } });
  await screen.findByText("Manual order");
  expect(screen.getByRole("button", { name: "Add server" })).toBeEnabled();
});

it("offers only the roles each server field allows and starts every new permission locked", async () => {
  const profile = { key: "profile", label: "Profile", control: "SELECT" };
  const folder = { key: "folder", label: "Folder", control: "SELECT" };
  describeConnection.mockResolvedValue({
    display_name: "Desk",
    media_types: ["movie"],
    variants: [],
    suggested_config: {},
    requester_fields: [profile],
    approver_fields: [profile, folder],
  });
  renderEditor();
  const control = await screen.findByRole("combobox", { name: "Folder" });
  expect(control).toHaveTextContent("Locked");
  HTMLElement.prototype.scrollIntoView ??= () => {};
  fireEvent.keyDown(control, { key: "ArrowDown" });
  expect(await screen.findByRole("option", { name: "Approver" })).toBeVisible();
  expect(screen.queryByRole("option", { name: "Requester" })).toBeNull();
  expect(screen.queryByRole("option", { name: "Both" })).toBeNull();
});

function renderEditor(source: RequestIntegration | null = null, withLibrary = false) {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <Dialog open>
        <DialogContent>
          <RequestServerEditor
            source={source}
            installations={[
              {
                installationID: 1,
                pluginID: "desk",
                capability: {
                  type: "request_router.v1",
                  id: "orders",
                  display_name: "Desk",
                  config_schema: withLibrary
                    ? pluginInstallations.data[0]?.capabilities[0]?.config_schema
                    : undefined,
                  request_router: {
                    api_key_optional: true,
                    base_url_optional: true,
                    fulfillment_revision: 1,
                  },
                },
              },
            ]}
            routes={[]}
            servers={[]}
            routing={{ mode: "standard", plan_movies: true, plan_series: false }}
            onDone={() => {}}
          />
        </DialogContent>
      </Dialog>
    </QueryClientProvider>,
  );
}

async function chooseProfiles(control: HTMLElement, name: string) {
  HTMLElement.prototype.scrollIntoView ??= () => {};
  fireEvent.keyDown(control, { key: "ArrowDown" });
  fireEvent.click(await screen.findByRole("option", { name }));
}

it("saves selected movie profiles and their default independently for each destination", async () => {
  const profiles = [
    { value: "1", label: "Any" },
    { value: "2", label: "HD" },
    { value: "3", label: "SD" },
  ];
  describeConnection.mockResolvedValue({
    display_name: "Desk",
    media_types: ["movie"],
    variants: [
      { id: "original", label: "Standard" },
      { id: "uhd", label: "4K" },
    ],
    suggested_config: {},
    profile_catalogs: [
      { media_type: "movie", variant_id: "original", source: "a", profiles, default: "1" },
      {
        media_type: "movie",
        variant_id: "uhd",
        source: "b",
        profiles: [{ value: "2", label: "Ultra-HD" }],
      },
    ],
  });
  const saved = vi.fn();
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    saved(input instanceof Request ? await input.json() : JSON.parse(String(init?.body)));
    return Response.json({ id: "saved" }, { headers: { ETag: "revision" } });
  });
  try {
    renderEditor();
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Library" } });
    const standard = await screen.findByRole("combobox", { name: /Movies · Standard/ });
    await chooseProfiles(standard, "Selected profiles");
    fireEvent.click(screen.getByRole("radio", { name: "Default · HD" }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Any" }));
    await chooseProfiles(
      screen.getByRole("combobox", { name: /Movies · 4K/ }),
      "Selected profiles",
    );
    expect(screen.getByRole("checkbox", { name: "Ultra-HD" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "Add server" }));
    await waitFor(() =>
      expect(saved).toHaveBeenCalledWith(
        expect.objectContaining({
          profile_policies: {
            "movie:original": { allowed: ["2", "3"], default: "2", source: "a" },
            "movie:uhd": { allowed: ["2"], default: "2", source: "b" },
          },
        }),
      ),
    );
  } finally {
    vi.unstubAllGlobals();
  }
});

it("removes the connection default from permissions when a destination overrides it", async () => {
  const profiles = [
    { value: "1", label: "HD-1080p" },
    { value: "2", label: "HD-720p" },
  ];
  describeConnection.mockResolvedValue({
    display_name: "Desk",
    media_types: ["movie"],
    variants: [{ id: "original", label: "Standard" }],
    requester_fields: [
      {
        key: "print",
        role: "profile",
        label: "Quality profile",
        control: "SELECT",
        options: profiles,
      },
    ],
    profile_catalogs: [
      { media_type: "movie", variant_id: "original", source: "a", profiles, default: "1" },
    ],
  });
  renderEditor({
    id: "desk",
    name: "Desk",
    enabled: true,
    base_url: "",
    installation_id: 1,
    capability_id: "orders",
    plugin_config: { print: 1 },
  });
  const control = await screen.findByRole("combobox", { name: /Movies · Standard/ });
  expect(screen.getByText("Default · HD-1080p")).toBeVisible();
  await chooseProfiles(control, "Selected profiles");
  fireEvent.click(screen.getByRole("radio", { name: "Default · HD-720p" }));
  expect(screen.queryByText("Default · HD-1080p")).toBeNull();
  await chooseProfiles(control, "All compatible profiles");
  expect(screen.getByText("Default · HD-1080p")).toBeVisible();
});

it("only allows clearing saved restrictions for media with planning off", async () => {
  const profiles = [
    { value: "1", label: "SD" },
    { value: "2", label: "HD" },
  ];
  describeConnection.mockResolvedValue({
    display_name: "Desk",
    media_types: ["movie", "series"],
    variants: [
      { id: "original", label: "Standard" },
      { id: "uhd", label: "4K" },
    ],
    profile_catalogs: [
      { media_type: "movie", variant_id: "original", source: "a", profiles, default: "1" },
      { media_type: "series", variant_id: "original", source: "b", profiles, default: "2" },
      { media_type: "series", variant_id: "uhd", source: "c", profiles, default: "1" },
    ],
  });
  renderEditor({
    id: "desk",
    name: "Desk",
    enabled: true,
    base_url: "",
    installation_id: 1,
    capability_id: "orders",
    profile_policies: { "series:original": { default: "2", allowed: ["1", "2"], source: "b" } },
  });
  expect(await screen.findByRole("combobox", { name: "Movies · Standard" })).toBeEnabled();
  expect(screen.queryByRole("combobox", { name: "Series · 4K" })).toBeNull();
  expect(screen.queryByRole("radio", { name: "Default · SD" })).toBeNull();
  expect(screen.getByText("Series · Standard")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Remove restriction" }));
  expect(screen.queryByText("Series · Standard")).toBeNull();
  expect(screen.queryByRole("combobox", { name: "Series · Standard" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Remove restriction" })).toBeNull();
});

it("keeps the detected service and library choices during refresh but waits to save the edited settings", async () => {
  const radarr = {
    display_name: "Radarr",
    media_types: ["movie"],
    variants: [{ id: "original", label: "Standard" }],
  };
  describeConnection.mockResolvedValueOnce(radarr);
  loadOptions.mockResolvedValue({
    quality_profile_id: [{ value: "1", label: "HD-1080p" }],
    tags: [],
  });
  renderEditor(
    {
      id: "radarr",
      name: "Test server",
      etag: "revision",
      enabled: true,
      base_url: "",
      installation_id: 1,
      capability_id: "orders",
      plugin_config: { service_kind: "radarr", quality_profile_id: 1 },
    },
    true,
  );
  const detected = await screen.findByText(/Detected Radarr/);
  const save = screen.getByRole("button", { name: "Save" });
  expect(save).toBeEnabled();
  let finish!: (value: typeof radarr) => void;
  const refresh = new Promise<typeof radarr>((resolve) => {
    finish = resolve;
  });
  const pending = vi.fn(() => refresh);
  describeConnection.mockImplementationOnce(pending);
  fireEvent.click(screen.getByRole("switch", { name: "Search on add" }));
  expect(detected).toBeVisible();
  expect(save).toBeDisabled();
  await waitFor(() => expect(pending).toHaveBeenCalled());
  expect(detected).toBeVisible();
  expect(screen.getByText("No options available.")).toBeVisible();
  expect(screen.getByRole("combobox", { name: /Quality profile/ })).toHaveTextContent("HD-1080p");
  expect(save).toBeDisabled();
  finish(radarr);
  await waitFor(() => expect(save).toBeEnabled());
  expect(screen.getByRole("switch", { name: "Search on add" })).not.toBeChecked();

  describeConnection.mockRejectedValueOnce(new Error("offline"));
  fireEvent.change(screen.getByLabelText("URL (optional)"), {
    target: { value: "https://other.test" },
  });
  expect(screen.queryByText(/Detected Radarr/)).toBeNull();
  expect(screen.queryByText("HD-1080p")).toBeNull();
  await screen.findByText(/load root folders and profiles/);
  expect(save).toBeDisabled();
});
