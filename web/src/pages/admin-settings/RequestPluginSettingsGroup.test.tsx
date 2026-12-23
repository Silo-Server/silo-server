import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import type { PluginInstallation } from "@/api/types";
import { field } from "@/components/admin/plugins/adminFormField.test-support";
import {
  json,
  problem,
  RequestTestApp,
  requestServer,
} from "@/components/requests/requestSystem.test-support";
import { RequestPluginSettingsGroup } from "./RequestPluginSettingsGroup";

const entry = (key: string, title: string) => ({
  key,
  title,
  description: `About ${title}`,
  json_schema:
    '{"type":"object","properties":{"url":{"type":"string"},"api_key":{"type":"string","writeOnly":true},"folder":{"type":"string"}}}',
  required: false,
  check_before_save: true,
  destination_fields: ["url"],
  admin_form: {
    fields: [
      field("url", "Address", "TEXT"),
      field("api_key", "API key", "PASSWORD", { secret: true }),
      field("folder", "Folder", "SELECT", { dynamic_options: true }),
    ],
  },
});
const installation = {
  id: 4,
  plugin_id: "a.plugin",
  connection_check_supported: true,
  global_config_schema: [entry("one", "One"), entry("two", "Two")],
  global_configs: [
    { key: "one", value: { url: "http://one", folder: "/a" }, configured_secrets: ["api_key"] },
  ],
} as unknown as PluginInstallation;

const CONFIG = "/admin/plugins/installations/4/config";
const found = {
  success: true,
  message: "Connection successful.",
  options: { folder: [{ value: "/a", label: "Folder A" }] },
};

beforeEach(() => {
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
  vi.spyOn(toast, "success").mockReturnValue("");
  vi.spyOn(toast, "error").mockReturnValue("");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function open(save: () => Response) {
  const server = requestServer({
    [`POST ${CONFIG}/test`]: () => json(found),
    [`PUT ${CONFIG}`]: save,
  });
  const page = (shown: PluginInstallation) => (
    <RequestTestApp>
      <RequestPluginSettingsGroup installation={shown} />
    </RequestTestApp>
  );
  const { rerender } = render(page(installation));
  return {
    server,
    user: userEvent.setup(),
    show: (next: PluginInstallation) => rerender(page(next)),
  };
}

describe("The settings of a request plugin", () => {
  it("contacts a server only once its settings are opened, and marks what a save refuses", async () => {
    const { server, user } = open(() =>
      problem("validation_failed", 422, {
        detail: "Check the marked settings.",
        errors: [{ location: "body.value.folder", code: "invalid", detail: "Choose a folder." }],
      }),
    );
    expect(screen.getByRole("button", { name: /Two.*Not set up/ })).toBeInTheDocument();
    expect(server.sent(`POST ${CONFIG}/test`)).toEqual([]);

    await user.click(screen.getByRole("button", { name: /One/ }));
    expect(await screen.findByText("Folder A")).toBeInTheDocument();
    // The saved key is never shown, and leaving it empty keeps it.
    expect(screen.getByLabelText("API key")).toHaveValue("");
    expect(server.sent(`POST ${CONFIG}/test`)).toEqual([
      { key: "one", value: { url: "http://one", folder: "/a" }, clear_secrets: [] },
    ]);

    await user.click(screen.getByRole("button", { name: "Save config" }));
    expect(await screen.findByText("Choose a folder.")).toBeInTheDocument();
    expect(toast.success).not.toHaveBeenCalled();
  });

  it("asks before it removes a server, and then clears all of it", async () => {
    const { server, user, show } = open(() => new Response(null, { status: 204 }));
    await user.click(screen.getByRole("button", { name: /One/ }));
    await user.click(await screen.findByRole("button", { name: "Remove" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Remove One?" });
    expect(server.sent(`PUT ${CONFIG}`)).toEqual([]);

    await user.click(within(dialog).getByRole("button", { name: "Remove" }));
    await waitFor(() =>
      expect(server.sent(`PUT ${CONFIG}`)).toEqual([
        { key: "one", value: { url: null, folder: null }, clear_secrets: ["api_key"] },
      ]),
    );
    // Nothing of the removed server is left to choose from.
    show({ ...installation, global_configs: [] } as PluginInstallation);
    expect(screen.getByLabelText("Address")).toHaveValue("");
    expect(screen.queryByText("Folder")).toBeNull();
    expect(screen.queryByRole("button", { name: "Remove" })).toBeNull();
  });
});
