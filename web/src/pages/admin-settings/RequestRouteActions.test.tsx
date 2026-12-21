import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, fireEvent } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { useState } from "react";
import type { RouteActions } from "./requestRoutingModel";
import { RequestRouteActions } from "./RequestRouteActions";

afterEach(() => vi.unstubAllGlobals());

function DestinationEditor({
  mediaType,
  change,
  selectable = false,
  seerr = false,
  savedTier = false,
}: {
  mediaType: "movie" | "series";
  change: (actions: RouteActions) => void;
  selectable?: boolean;
  seerr?: boolean;
  savedTier?: boolean;
}) {
  const [actions, setActions] = useState<RouteActions>([
    {
      slot: "original",
      variant_id: "original",
      integration_id: "desk",
      required: !selectable,
      skip: false,
    },
  ]);
  const server = {
    id: "desk",
    name: "Desk",
    enabled: true,
    base_url: "",
    installation_id: 1,
    plugin_id: seerr ? "silo.requests.seerr" : "desk",
    capability_id: seerr ? "seerr" : "desk",
    profile_policies: { "movie:original": { source: "test", allowed: ["2", "3"], default: "2" } },
  };
  return (
    <RequestRouteActions
      actions={savedTier ? [] : actions}
      hasLegacyDestinations={savedTier}
      scope={{
        mediaType,
        planning: true,
        versionsSupported: true,
        servers: [server],
        allServers: [server],
        rules: [],
        fallback: undefined,
        names: {},
        language: "en",
        forceDual: false,
        lookups: { users: [], brands: [] },
        installations: [
          {
            installationID: 1,
            pluginID: server.plugin_id,
            capability: {
              id: server.capability_id,
              type: "request_router.v1",
              display_name: "Desk",
              config_schema: [
                {
                  key: "connection",
                  title: "Connection",
                  required: true,
                  json_schema: "{}",
                  admin_form: {
                    fields: [
                      {
                        key: "service_kind",
                        label: "Connection setting",
                        control: "SWITCH",
                        secret: false,
                        required: false,
                        multiline: false,
                      },
                    ],
                  },
                },
              ],
              request_router: {
                api_key_optional: true,
                base_url_optional: true,
                fulfillment_revision: 1,
                supports_results: selectable,
              },
            },
          },
        ],
      }}
      onChange={(next) => {
        setActions(next);
        change(next);
      }}
    >
      {savedTier ? <div>Saved destination</div> : null}
    </RequestRouteActions>
  );
}

it("keeps saved tier destinations editable after a router adopts results", () => {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <DestinationEditor mediaType="movie" change={() => {}} selectable savedTier />
    </QueryClientProvider>,
  );
  expect(screen.getByText("Saved destination")).toBeVisible();
});

it("does not substitute connection controls for missing provider action controls", async () => {
  vi.stubGlobal("fetch", async () =>
    Response.json({
      variants: [{ id: "original", label: "Original", result_ref: "dub", requestable: true }],
      route_fields: ["service_kind"],
    }),
  );
  render(
    <QueryClientProvider client={new QueryClient()}>
      <DestinationEditor mediaType="movie" change={() => {}} selectable />
    </QueryClientProvider>,
  );
  await screen.findByRole("checkbox", { name: "Only when selected" });
  expect(screen.queryByLabelText("Connection setting")).toBeNull();
});

it("refreshes destination settings when switching media on the same connection", async () => {
  vi.stubGlobal("fetch", async (input: RequestInfo | URL) => {
    const url = new URL(
      input instanceof Request ? input.url : String(input),
      "http://example.test",
    );
    const media = url.searchParams.get("media_type");
    return Response.json({
      variants: [{ id: "original", label: "Original", default: true }],
      route_fields: ["destination"],
      route_controls: [{ key: "destination", control: "TEXT", label: media + " destination" }],
    });
  });
  const client = new QueryClient();
  const editor = (mediaType: "movie" | "series") => (
    <QueryClientProvider client={client}>
      <DestinationEditor mediaType={mediaType} change={() => {}} />
    </QueryClientProvider>
  );
  const view = render(editor("movie"));
  await screen.findByLabelText("movie destination");
  view.rerender(editor("series"));
  await screen.findByLabelText("series destination");
  expect(screen.queryByLabelText("movie destination")).toBeNull();
});

function optionalCopy(slot: string, explicitOnly: boolean) {
  const change = vi.fn();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <RequestRouteActions
        actions={[
          {
            slot,
            variant_id: "uhd",
            integration_id: "test",
            required: false,
            skip: false,
            explicit_only: explicitOnly,
          },
        ]}
        scope={{
          planning: true,
          versionsSupported: true,
          mediaType: "movie",
          rules: [],
          fallback: undefined,
          servers: [],
          allServers: [],
          installations: [],
          names: {},
          language: "en",
          forceDual: false,
          lookups: { users: [], brands: [] },
        }}
        onChange={change}
      >
        {null}
      </RequestRouteActions>
    </QueryClientProvider>,
  );
  return change;
}

it("does not offer selection-only delivery for a custom slot", () => {
  optionalCopy("dub", false);
  expect(screen.queryByRole("checkbox", { name: "Only when selected" })).toBeNull();
});

it("allows selecting and renaming a requestable custom slot and uses the declared profile field", async () => {
  vi.stubGlobal("fetch", async () =>
    Response.json({
      variants: [
        {
          id: "original",
          label: "Original",
          default: true,
          result_ref: "result-1",
          requestable: true,
        },
      ],
      route_fields: ["print", "other_server_id"],
      route_controls: [
        { key: "print", role: "profile", control: "NUMBER", label: "Print" },
        { key: "other_server_id", control: "TEXT", label: "Other" },
      ],
      profile_catalogs: [
        {
          media_type: "movie",
          variant_id: "original",
          source: "test",
          default: "1",
          profiles: [
            { value: "1", label: "Draft" },
            { value: "2", label: "Final" },
          ],
        },
      ],
    }),
  );
  const change = vi.fn();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <DestinationEditor mediaType="movie" change={change} selectable />
    </QueryClientProvider>,
  );
  expect(await screen.findByRole("combobox", { name: "Print" })).toHaveTextContent("Final");
  expect(screen.getByRole("textbox", { name: "Other" })).toBeEnabled();
  fireEvent.click(screen.getByRole("checkbox", { name: "Only when selected" }));
  fireEvent.change(screen.getByRole("combobox", { name: "Name" }), {
    target: { value: "subtitle" },
  });
  expect(change.mock.lastCall?.[0][0]).toMatchObject({ slot: "subtitle", explicit_only: true });
});

it("clears the selection-only flag when a copy becomes mandatory", () => {
  const change = optionalCopy("uhd", true);
  fireEvent.click(screen.getByRole("checkbox", { name: "Required" }));
  expect(change.mock.calls[0]?.[0][0].required).toBe(true);
  expect(change.mock.calls[0]?.[0][0].explicit_only).toBeFalsy();
});

it("restricts renaming to selectable slots while keeping the order selection-only", async () => {
  const change = optionalCopy("uhd", true);
  const slot = screen.getByRole("combobox", { name: "Name" });
  expect(slot).toHaveTextContent("uhd");
  HTMLElement.prototype.scrollIntoView ??= () => {};
  fireEvent.keyDown(slot, { key: "ArrowDown" });
  const slots = await screen.findAllByRole("option");
  expect(slots.map((o) => o.textContent)).toEqual(["standard", "uhd"]);
  fireEvent.click(slots[0]!);
  expect(change.mock.calls[0]?.[0][0]).toMatchObject({ slot: "standard", explicit_only: true });
});

it("narrows the server's allowed profiles and resets only the rule's restriction", async () => {
  vi.stubGlobal("fetch", async () =>
    Response.json({
      variants: [{ id: "original", label: "Standard", default: true }],
      route_fields: ["profile_id"],
      route_controls: [{ key: "profile_id", control: "NUMBER", label: "Quality profile" }],
      profile_catalogs: [
        {
          media_type: "movie",
          variant_id: "original",
          source: "test",
          default: "1",
          profiles: [
            { value: "1", label: "Any" },
            { value: "2", label: "HD" },
            { value: "3", label: "SD" },
          ],
        },
      ],
    }),
  );
  const change = vi.fn();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <DestinationEditor mediaType="movie" change={change} />
    </QueryClientProvider>,
  );
  const picker = await screen.findByRole("combobox", { name: "Available quality profiles" });
  HTMLElement.prototype.scrollIntoView ??= () => {};
  fireEvent.keyDown(picker, { key: "ArrowDown" });
  fireEvent.click(await screen.findByRole("option", { name: "Selected profiles" }));
  expect(screen.queryByRole("checkbox", { name: "Any" })).toBeNull();
  expect(screen.getByRole("radio", { name: "Default · HD" })).toBeChecked();
  fireEvent.click(screen.getByRole("checkbox", { name: "HD" }));
  expect(change.mock.lastCall?.[0][0].profile_policy).toEqual({
    source: "test",
    default: "3",
    allowed: ["3"],
  });
  fireEvent.keyDown(picker, { key: "ArrowDown" });
  fireEvent.click(await screen.findByRole("option", { name: "Inherit from server" }));
  expect(change.mock.lastCall?.[0][0].profile_policy).toEqual({});
});

it("prevents a route from bypassing the server profile list with a different downstream server", async () => {
  vi.stubGlobal("fetch", async () =>
    Response.json({
      variants: [{ id: "original", label: "Standard", default: true }],
      route_fields: ["radarr_server_id", "profile_id"],
      route_controls: [
        {
          key: "radarr_server_id",
          control: "SELECT",
          label: "Radarr server",
          options: [{ value: "2", label: "Alternative" }],
        },
        { key: "profile_id", control: "NUMBER", label: "Quality profile" },
      ],
      profile_catalogs: [
        {
          media_type: "movie",
          variant_id: "original",
          source: "test",
          default: "1",
          profiles: [
            { value: "1", label: "Any" },
            { value: "2", label: "HD" },
            { value: "3", label: "SD" },
          ],
        },
      ],
    }),
  );
  render(
    <QueryClientProvider client={new QueryClient()}>
      <DestinationEditor mediaType="movie" change={() => {}} seerr />
    </QueryClientProvider>,
  );
  await screen.findByRole("combobox", { name: "Available quality profiles" });
  expect(screen.queryByRole("combobox", { name: "Radarr server" })).toBeNull();
  expect(screen.getByRole("combobox", { name: "Quality profile" })).toHaveTextContent("HD");
});
