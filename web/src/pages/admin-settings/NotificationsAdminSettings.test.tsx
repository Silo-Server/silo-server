// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import NotificationsAdminSettings from "./NotificationsAdminSettings";
import { fakeSettingsForm } from "./settingsForm.test-support";

const state = vi.hoisted(() => ({ values: {} as Record<string, string> }));

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: () => fakeSettingsForm(state.values),
}));
vi.mock("@/hooks/useRestartKeys", () => ({ useRestartKeys: () => new Set<string>() }));
vi.mock("@/hooks/queries/admin/serverNotificationChannels", async (original) => ({
  ...(await original<typeof import("@/hooks/queries/admin/serverNotificationChannels")>()),
  useServerNotificationChannels: () => ({ data: [] }),
}));

afterEach(cleanup);

function renderRelay(values: Record<string, string>) {
  state.values = values;
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <NotificationsAdminSettings />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole("button", { name: /Silo Push Relay/, expanded: false }));
  if (!screen.queryByLabelText("Relay URL"))
    for (const toggle of screen.getAllByRole("button", { name: /Advanced/, expanded: false }))
      fireEvent.click(toggle);
  return (value: string) =>
    fireEvent.change(screen.getByLabelText("Relay URL"), { target: { value } });
}

// Clearing stops mobile push, so the page must not suggest it for a URL the
// server can never register.
it("suggests clearing a working relay credential only for a usable relay URL", () => {
  const enterURL = renderRelay({
    "notifications.push_relay_deployment_id": "deployment-1",
    "notifications.push_relay_key_prefix": "srk_live",
  });

  for (const url of ["http://relay.example.test", "https://relay.example.test/v1", "relay"]) {
    enterURL(url);
    expect(screen.queryByText(/clear the credential/), url).toBeNull();
    expect(screen.getByText(/Enter an HTTPS address/), url).toBeTruthy();
  }

  enterURL("https://relay.example.test/");
  expect(screen.getByText(/clear the credential/)).toBeTruthy();
  expect(screen.queryByText(/Enter an HTTPS address/)).toBeNull();
});

it("does not submit an unusable relay URL for a first registration", () => {
  const enterURL = renderRelay({});
  const register = () => screen.getByRole<HTMLButtonElement>("button", { name: "Register relay" });

  enterURL("http://relay.example.test");
  expect(register().disabled).toBe(true);
  enterURL("https://relay.example.test");
  expect(register().disabled).toBe(false);
});
