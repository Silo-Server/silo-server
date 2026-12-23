import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { PluginDestinationsSection } from "./PluginDestinationsSection";

const state = vi.hoisted(() => ({
  etag: '"r1"',
  update: vi.fn(),
  remove: vi.fn(),
}));
// field is one flat destination form field, as the server describes it:
// optional members the plugin doesn't declare are absent.
function field(overrides: Record<string, unknown>) {
  return {
    control: "text",
    type: "string",
    required: false,
    secret: false,
    ...overrides,
  };
}

vi.mock("@/api/v2/notifications", () => ({ notificationScope: () => "synthetic-profile" }));
vi.mock("@/hooks/queries/notifications", () => ({
  useNotificationPreferences: () => ({ data: undefined }),
}));
vi.mock("@/hooks/queries/notificationWebhooks", () => ({
  useNotificationCapability: () => ({
    isSuccess: true,
    data: { plugin_destinations: { available: true, max_per_profile: 10 } },
  }),
}));
vi.mock("@/hooks/queries/notificationPluginDestinations", async () => ({
  pluginDestinationErrorMessage: (_: unknown, fallback: string) => fallback,
  pluginSettingsFieldErrors: (
    await vi.importActual<typeof import("@/hooks/queries/notificationPluginDestinations")>(
      "@/hooks/queries/notificationPluginDestinations",
    )
  ).pluginSettingsFieldErrors,
  pluginDestinationNameError: (
    await vi.importActual<typeof import("@/hooks/queries/notificationPluginDestinations")>(
      "@/hooks/queries/notificationPluginDestinations",
    )
  ).pluginDestinationNameError,
  pluginSettingsRejection: (
    await vi.importActual<typeof import("@/hooks/queries/notificationPluginDestinations")>(
      "@/hooks/queries/notificationPluginDestinations",
    )
  ).pluginSettingsRejection,
  useNotificationPluginChannels: () => ({
    data: [
      {
        plugin_id: "ntfy",
        capability_id: "push",
        display_name: "ntfy",
        description: "",
        settings_form: {
          fields: [
            field({ key: "topic", label: "Topic", required: true }),
            field({ key: "tag", label: "Tag", min_length: 2 }),
            field({ key: "priority", label: "Priority", control: "number", type: "integer" }),
            field({ key: "token", label: "Token", control: "password", secret: true }),
            // Valid Go RE2 that JavaScript's RegExp reads differently.
            field({ key: "slug", label: "Slug", pattern: "\\A[a-z]+\\z" }),
            // A key that names an Object.prototype member.
            field({ key: "constructor", label: "Server" }),
          ],
        },
      },
    ],
  }),
  useNotificationPluginDestinations: () => ({
    isLoading: false,
    data: [
      {
        id: "dest-1",
        etag: state.etag,
        name: "Phone",
        plugin_id: "ntfy",
        capability_id: "push",
        channel_name: "ntfy",
        available: true,
        enabled: true,
        settings: { topic: "alerts", tag: "tv", priority: 3 },
        secret_settings_set: ["token"],
        notify_next_up: true,
        notify_requests: true,
        consecutive_failures: 0,
      },
    ],
  }),
  useCreateNotificationPluginDestination: () => ({ mutate: vi.fn(), isPending: false }),
  useUpdateNotificationPluginDestination: () => ({ mutate: state.update, isPending: false }),
  useDeleteNotificationPluginDestination: () => ({ mutate: state.remove, isPending: false }),
  useTestNotificationPluginDestination: () => ({ mutate: vi.fn(), isPending: false }),
}));

beforeEach(() => {
  state.etag = '"r1"';
  state.update.mockReset();
  state.remove.mockReset();
});
afterEach(cleanup);

it("sends only the settings the user changed, typed as the form declares, and clears with null", () => {
  render(<PluginDestinationsSection />);
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  fireEvent.change(screen.getByLabelText("Tag"), { target: { value: "" } });
  fireEvent.change(screen.getByLabelText("Priority"), { target: { value: "4" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));

  expect(state.update).toHaveBeenCalledOnce();
  // Untouched settings, the stored token among them, aren't sent.
  expect(state.update.mock.calls[0]?.[0]?.settings).toEqual({ tag: null, priority: 4 });
});

it("clears a saved optional secret on save, and typing a new value replaces it instead", () => {
  render(<PluginDestinationsSection />);
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  fireEvent.click(screen.getByRole("button", { name: "Clear saved secret" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));

  expect(state.update).toHaveBeenCalledOnce();
  expect(state.update.mock.calls[0]?.[0]?.clear_secrets).toEqual(["token"]);
  expect(state.update.mock.calls[0]?.[0]).not.toHaveProperty("settings");

  // Typing in another field keeps the clear.
  state.update.mockReset();
  fireEvent.change(screen.getByLabelText("Tag"), { target: { value: "movies" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(state.update.mock.calls[0]?.[0]?.clear_secrets).toEqual(["token"]);
  expect(state.update.mock.calls[0]?.[0]?.settings).toEqual({ tag: "movies" });

  state.update.mockReset();
  fireEvent.click(screen.getByRole("button", { name: "Keep saved secret" }));
  fireEvent.click(screen.getByRole("button", { name: "Clear saved secret" }));
  fireEvent.change(screen.getByLabelText(/Token/), { target: { value: "fresh" } });
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  expect(state.update.mock.calls[0]?.[0]?.clear_secrets).toBeUndefined();
  expect(state.update.mock.calls[0]?.[0]?.settings).toMatchObject({ token: "fresh" });
});
