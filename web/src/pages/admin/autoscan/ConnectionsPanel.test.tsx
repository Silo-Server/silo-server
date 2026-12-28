import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { expect, it, vi } from "vitest";
import type { RequestIntegration } from "@/api/types";
import ConnectionsPanel from "./ConnectionsPanel";
import { setupAutoscanAdmin } from "./autoscanTestSession.test-support";

setupAutoscanAdmin({ pointerCapture: true });

async function editLinkedConnection(
  servers: Pick<RequestIntegration, "id" | "name" | "enabled" | "plugin_config">[],
  integrationId: string | null = "old",
) {
  const connection = {
    id: "movies",
    name: "Movies",
    kind: "radarr",
    request_integration_id: integrationId,
    // A connection linked after manual setup may still have its former key.
    has_api_key: true,
  };
  const checks: unknown[] = [];
  const updates: unknown[] = [];
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    const path = new URL(url, location.origin).pathname;
    if (path === "/api/v2/admin/autoscan/connections/test") {
      checks.push(JSON.parse(String(init.body)));
      return Response.json({ ok: true });
    }
    if (path === "/api/v2/admin/autoscan/connections/movies" && init.method === "PUT") {
      updates.push(JSON.parse(String(init.body)));
      return Response.json(connection);
    }
    const items = path === "/api/v2/admin/request-integrations" ? servers : [connection];
    return Response.json({ items, page: { has_more: false } });
  });
  render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient()}>
        <ConnectionsPanel />
      </QueryClientProvider>
    </MemoryRouter>,
  );
  fireEvent.click(await screen.findByRole("button", { name: "Edit connection" }));
  return { checks, updates };
}

it("requires new credentials to detach a missing request server and tests the draft", async () => {
  const { checks, updates } = await editLinkedConnection([]);
  fireEvent.click(screen.getByRole("combobox", { name: "Connection type" }));
  fireEvent.click(await screen.findByRole("option", { name: "Enter credentials manually" }));
  expect(screen.getByRole("combobox", { name: "Service" })).toBeDisabled();
  const draft = { base_url: "https://movies.invalid", api_key_ref: "synthetic" };
  fireEvent.change(screen.getByLabelText("Base URL"), { target: { value: draft.base_url } });
  const test = screen.getByRole("button", { name: "Test connection" });
  const save = screen.getByRole("button", { name: "Save changes" });
  expect(test).toBeDisabled();
  expect(save).toBeDisabled();

  fireEvent.change(screen.getByLabelText("API key"), { target: { value: draft.api_key_ref } });
  fireEvent.click(test);
  await waitFor(() => expect(checks).toEqual([draft]));
  fireEvent.click(save);
  await waitFor(() => expect(updates).toEqual([{ ...draft, name: "Movies", kind: "radarr" }]));
});

it("never offers the dormant key after the linked request server was deleted", async () => {
  await editLinkedConnection([], null);
  fireEvent.change(screen.getByLabelText("Base URL"), { target: { value: "https://new.invalid" } });
  expect(screen.getByRole("button", { name: "Save changes" })).toBeDisabled();
});

it("only relinks to a compatible server and checks that server before saving", async () => {
  const radarr = { enabled: true, plugin_config: { service_kind: "radarr" } };
  const { checks, updates } = await editLinkedConnection([
    { ...radarr, id: "old", name: "Original" },
    { ...radarr, id: "new", name: "Replacement" },
    { ...radarr, id: "off", name: "Disabled", enabled: false },
    { id: "tv", name: "Shows", enabled: true, plugin_config: { service_kind: "sonarr" } },
  ]);
  fireEvent.click(await screen.findByText("Original (Radarr)"));
  const replacement = await screen.findByRole("option", { name: "Replacement (Radarr)" });
  expect(screen.queryAllByRole("option", { name: /Shows|Disabled/ })).toHaveLength(0);
  fireEvent.click(replacement);
  fireEvent.click(screen.getByRole("button", { name: "Test connection" }));
  const link = { request_integration_id: "new" };
  await waitFor(() => expect(checks).toEqual([link]));
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(updates).toEqual([{ ...link, name: "Replacement", kind: "radarr" }]));
});
