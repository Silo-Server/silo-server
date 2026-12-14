import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, fireEvent } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { RequestRouteActions } from "./RequestRouteActions";

afterEach(() => vi.unstubAllGlobals());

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
  const server = {
    id: "desk",
    name: "Desk",
    enabled: true,
    base_url: "",
    installation_id: 1,
    capability_id: "desk",
  };
  const editor = (mediaType: "movie" | "series") => (
    <QueryClientProvider client={client}>
      <RequestRouteActions
        actions={[
          {
            slot: "original",
            variant_id: "original",
            integration_id: "desk",
            required: true,
            skip: false,
          },
        ]}
        scope={{
          mediaType,
          planning: true,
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
              pluginID: "desk",
              capability: {
                id: "desk",
                type: "request_router.v1",
                display_name: "Desk",
                request_router: {
                  api_key_optional: true,
                  base_url_optional: true,
                  fulfillment_revision: 1,
                },
              },
            },
          ],
        }}
        onChange={() => {}}
      >
        {null}
      </RequestRouteActions>
    </QueryClientProvider>
  );
  const view = render(editor("movie"));
  await screen.findByLabelText("movie destination");
  view.rerender(editor("series"));
  await screen.findByLabelText("series destination");
  expect(screen.queryByLabelText("movie destination")).toBeNull();
});

it("clears the selection-only flag when a copy becomes mandatory", () => {
  const change = vi.fn();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <RequestRouteActions
        actions={[
          {
            slot: "uhd",
            variant_id: "uhd",
            integration_id: "test",
            required: false,
            skip: false,
            explicit_only: true,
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
  fireEvent.click(screen.getByRole("checkbox", { name: "Required" }));
  expect(change.mock.calls[0]?.[0][0].required).toBe(true);
  expect(change.mock.calls[0]?.[0][0].explicit_only).toBeFalsy();
});
