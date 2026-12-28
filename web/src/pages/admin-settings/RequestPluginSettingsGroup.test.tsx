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
import { useAdminRequestSystem } from "@/hooks/queries/admin/requestSystem";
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
  vi.useRealTimers();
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

  it("shows what the plugin takes once the server has asked it about new settings", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let ready = false;
    requestServer({
      [`POST ${CONFIG}/test`]: () => json(found),
      [`PUT ${CONFIG}`]: () => new Response(null, { status: 204 }),
      "GET /admin/request-system": () =>
        json(
          {
            active: { plugin_id: installation.plugin_id, capability_id: "requests" },
            available: [],
            ready,
          },
          200,
          { ETag: '"1"' },
        ),
    });
    function Ready() {
      return <p>{useAdminRequestSystem().data?.ready ? "Takes requests" : "Not yet"}</p>;
    }
    render(
      <RequestTestApp>
        <RequestPluginSettingsGroup installation={installation} />
        <Ready />
      </RequestTestApp>,
    );
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    await user.click(screen.getByRole("button", { name: /One/ }));
    await screen.findByText("Folder A");
    await user.click(screen.getByRole("button", { name: "Save config" }));
    await waitFor(() => expect(toast.success).toHaveBeenCalled());
    await vi.advanceTimersByTimeAsync(1_000);
    expect(screen.getByText("Not yet")).toBeInTheDocument();
    ready = true;
    await vi.advanceTimersByTimeAsync(7_000);
    expect(await screen.findByText("Takes requests")).toBeInTheDocument();
  });

  it("adds, renames and removes the servers there can be several of, each on its own", async () => {
    const more = { ...entry("more", "More servers"), repeatable: true, name_field: "url" };
    const with_ = (...urls: string[]) =>
      ({
        ...installation,
        global_config_schema: [more],
        global_configs: urls.map((url) => ({
          key: `more/${url}`,
          value: { url, folder: "/a" },
          configured_secrets: ["api_key"],
        })),
      }) as unknown as PluginInstallation;
    const server = requestServer({
      [`POST ${CONFIG}/test`]: () => json(found),
      [`POST ${CONFIG}/entries`]: () => json({ key: "more/new2" }, 201),
      [`PUT ${CONFIG}`]: () => new Response(null, { status: 204 }),
      [`DELETE ${CONFIG}/entries/more/one`]: () => new Response(null, { status: 204 }),
    });
    const page = (shown: PluginInstallation) => (
      <RequestTestApp>
        <RequestPluginSettingsGroup installation={shown} />
      </RequestTestApp>
    );
    const { rerender } = render(page(with_("one", "two")));
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: /More servers.*one.*two/ }));

    // A new one can be given up without a trace.
    await user.click(screen.getByRole("button", { name: "Add to More servers" }));
    await waitFor(() => expect(screen.getByLabelText("Address")).toHaveFocus());
    await user.keyboard("x");
    await user.click(screen.getByRole("button", { name: "Remove" }));
    expect(screen.queryByLabelText("Address")).toBeNull();
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Add to More servers" })).toHaveFocus(),
    );

    await user.click(screen.getByRole("button", { name: "Add to More servers" }));
    await user.type(await screen.findByLabelText("Address"), "three");
    await user.type(screen.getByLabelText("API key"), "key");
    await user.click(screen.getByRole("button", { name: "Check connection" }));
    await user.click(await screen.findByRole("button", { name: "Save config" }));
    await waitFor(() => expect(screen.queryByLabelText("Address")).toBeNull());
    expect(server.sent(`POST ${CONFIG}/test`).at(-1)).toMatchObject({ key: "more/new" });
    expect(server.sent(`POST ${CONFIG}/entries`)).toEqual([
      { schema_key: "more", value: expect.objectContaining({ url: "three", api_key: "key" }) },
    ]);

    await user.click(screen.getByRole("button", { name: "two" }));
    await screen.findByText("Folder A");
    await user.click(screen.getByRole("button", { name: "Save config" }));
    await waitFor(() =>
      expect(server.sent(`PUT ${CONFIG}`)).toEqual([
        { key: "more/two", value: { url: "two", folder: "/a" }, clear_secrets: [] },
      ]),
    );

    // One more server elsewhere takes nothing back of what is being edited.
    await user.type(screen.getByLabelText("Address"), ".local");
    rerender(page(with_("one", "three", "two")));
    expect(screen.getByLabelText("Address")).toHaveValue("two.local");

    await user.click(screen.getByRole("button", { name: "one" }));
    await user.click((await screen.findAllByRole("button", { name: "Remove" }))[0]!);
    const dialog = await screen.findByRole("alertdialog", { name: "Remove one?" });
    await user.click(within(dialog).getByRole("button", { name: "Remove" }));
    await waitFor(() => expect(server.sent(`DELETE ${CONFIG}/entries/more/one`)).toHaveLength(1));
    rerender(page(with_("two")));
    expect(screen.queryByRole("button", { name: "one" })).toBeNull();
  });
});
