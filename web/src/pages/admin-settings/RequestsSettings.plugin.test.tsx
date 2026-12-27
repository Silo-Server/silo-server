import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  json,
  problem,
  RequestTestApp,
  requestServer,
} from "@/components/requests/requestSystem.test-support";
import RequestsSettings from "./RequestsSettings";

const plugin = { plugin_id: "a.plugin", capability_id: "requests" };
const option = {
  ...plugin,
  installation_id: "4",
  name: "The Plugin",
  description: "",
  uses_requester_email: false,
};
const builtInSystem = {
  active: null,
  share_requester_email: false,
  ready: false,
  available: [option],
};
const settings = {
  requests_enabled: true,
  global_max_requests: 5,
  global_window_days: 7,
  global_auto_approval_enabled: false,
  force_dual_quality: false,
  watchlist_requests: false,
  updated_at: "2026-12-01T00:00:00Z",
};
const extra = {
  key: "extra",
  shared: false,
  name: "Extra permission",
  description: "",
  media_types: ["movie"],
  suggested: "approval",
};
const PERMISSIONS = "/admin/request-permissions/a.plugin/requests";
const second = { plugin_id: "b.plugin", capability_id: "requests" };
const SECOND = "/admin/request-permissions/b.plugin/requests";

const tagged = (etag: string) => ({ ETag: `"${etag}"` });

function serve(system: object, extraRoutes: Parameters<typeof requestServer>[0] = {}) {
  return requestServer({
    "GET /admin/requests/capabilities": () =>
      json({ available: true, guarded_configuration: true, routing: true, state: "available" }),
    "GET /admin/request-settings": () => json(settings, 200, tagged("general")),
    "GET /admin/request-system": () => json(system, 200, tagged("system-1")),
    [`GET ${PERMISSIONS}`]: () =>
      json(
        { ...plugin, media_types: ["movie"], permissions: [extra], suggestions_accepted: true },
        200,
        tagged("catalog"),
      ),
    [`GET ${PERMISSIONS}/settings/server`]: () => json({ settings: [] }, 200, tagged("server-1")),
    "GET /admin/request-system/rules": () =>
      json({ supported: false, described: false, media_types: [], rules: [] }),
    ...extraRoutes,
  });
}

/** The first plugin runs requests, until the page switches to the second. */
function serveTwo(routes: Parameters<typeof requestServer>[0]) {
  let running = {
    ...builtInSystem,
    active: plugin,
    ready: true,
    available: [option, { ...option, ...second, name: "Second Plugin" }],
  };
  return serve(running, {
    "GET /admin/request-system": () => json(running, 200, tagged("system-1")),
    "PUT /admin/request-system": () => {
      running = { ...running, active: second };
      return json(running, 200, tagged("system-2"));
    },
    [`GET ${SECOND}`]: () =>
      json(
        {
          ...second,
          media_types: ["movie"],
          permissions: [{ ...extra, key: "other", name: "Other permission" }],
          suggestions_accepted: true,
        },
        200,
        tagged("second-catalog"),
      ),
    [`GET ${SECOND}/settings/server`]: () => json({ settings: [] }, 200, tagged("second-1")),
    ...routes,
  });
}

function open() {
  render(
    <RequestTestApp>
      <RequestsSettings />
    </RequestTestApp>,
  );
  return userEvent.setup();
}

async function choose(name: string, label: string) {
  fireEvent.keyDown(await screen.findByRole("combobox", { name }), { key: "ArrowDown" });
  fireEvent.click(await screen.findByRole("option", { name: label }));
}

async function switchTo(name: string) {
  await choose("Run requests with", name);
  const dialog = await screen.findByRole("alertdialog");
  fireEvent.click(within(dialog).getByRole("button", { name: "Switch" }));
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
}

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
  Element.prototype.hasPointerCapture = vi.fn(() => false);
  vi.spyOn(toast, "success").mockReturnValue("");
  vi.spyOn(toast, "error").mockReturnValue("");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("Requests settings and the request system", () => {
  it("asks before a plugin takes over, and stays open with the server's refusal", async () => {
    let running: object = builtInSystem;
    let answer = () =>
      problem("dependency_unavailable", 503, { detail: "The plugin did not answer." });
    const server = serve(builtInSystem, {
      "GET /admin/request-system": () => json(running, 200, tagged("system-1")),
      "PUT /admin/request-system": () => answer(),
    });
    const user = open();
    await choose("Run requests with", "The Plugin");
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).queryByRole("checkbox")).toBeNull();
    expect(server.sent("PUT /admin/request-system")).toEqual([]);

    await user.click(within(dialog).getByRole("button", { name: "Switch" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "The plugin did not answer.",
    );

    answer = () => {
      running = { ...builtInSystem, active: plugin, ready: true };
      return json(running, 200, tagged("system-2"));
    };
    await user.click(within(dialog).getByRole("button", { name: "Switch" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(server.sent("PUT /admin/request-system").at(-1)).toEqual({
      active: plugin,
      share_requester_email: false,
    });
    // The built-in servers and rules do nothing now; its limits still apply.
    expect(await screen.findByText("Extra permission")).toBeInTheDocument();
    expect(screen.queryByText("Servers")).toBeNull();
    expect(screen.getByRole("switch", { name: "Allow requests" })).toBeInTheDocument();
  });

  it("only imports servers with consent for this switch and lets an admin retry without it", async () => {
    const server = serve(
      {
        ...builtInSystem,
        available: [{ ...option, can_import: true, uses_requester_email: true }],
      },
      {
        "PUT /admin/request-system": () =>
          problem("validation_failed", 422, { detail: "Check the saved servers." }),
      },
    );
    const user = open();
    const ask = async () => {
      await choose("Run requests with", "The Plugin");
      const dialog = within(await screen.findByRole("alertdialog"));
      const consent = dialog.getByRole("checkbox");
      expect(consent).not.toBeChecked();
      await user.click(consent);
      return dialog;
    };
    const cancelled = await ask();
    await user.click(cancelled.getByRole("button", { name: "Cancel" }));
    expect(server.sent("PUT /admin/request-system")).toEqual([]);

    const dialog = await ask();
    const confirm = dialog.getByRole("button", { name: "Switch" });
    await user.click(confirm);
    expect(await dialog.findByRole("alert")).toHaveTextContent("Check the saved servers.");
    await user.click(dialog.getByRole("checkbox"));
    await user.click(confirm);
    await dialog.findByRole("alert");
    expect(server.sent("PUT /admin/request-system")).toEqual([
      { active: plugin, share_requester_email: false, import_existing: true },
      { active: plugin, share_requester_email: false },
    ]);
  });

  it("lets one media type differ from the general settings, and says what the others come to", async () => {
    const basic = {
      ...extra,
      key: "request",
      name: "Request titles",
      shared: true,
      media_types: ["movie", "series"],
    };
    const server = serve(
      { ...builtInSystem, active: plugin, ready: true },
      {
        [`GET ${PERMISSIONS}`]: () =>
          json(
            {
              ...plugin,
              media_types: ["movie", "series"],
              permissions: [basic],
              suggestions_accepted: true,
            },
            200,
            tagged("catalog"),
          ),
        [`PUT ${PERMISSIONS}/settings/server`]: (body) => json(body, 200, tagged("server-2")),
      },
    );
    const user = open();
    const [movies, series] = await screen.findAllByRole("group", { name: /^Request titles, / });
    // Nothing is left to decide on, and each menu says what it stands for.
    expect(screen.queryByText("New")).toBeNull();
    expect(within(movies!).getByText("Needs approval")).toBeInTheDocument();
    expect(within(movies!).getByText(/^5 requests per/)).toBeInTheDocument();
    fireEvent.keyDown(within(series!).getByRole("combobox", { name: "Access" }), {
      key: "ArrowDown",
    });
    fireEvent.click(await screen.findByRole("option", { name: "Off" }));
    await user.click(screen.getByRole("button", { name: /^Save/ }));
    await waitFor(() =>
      expect(server.sent(`PUT ${PERMISSIONS}/settings/server`)).toEqual([
        {
          settings: [
            expect.objectContaining({
              permission: "request",
              media_type: "series",
              level: "off",
              limit_mode: "inherit",
            }),
          ],
        },
      ]),
    );
  });

  it("saves the server's permissions with the page, and marks what the plugin added", async () => {
    const other = {
      permission: "older",
      media_type: "movie",
      level: "allowed",
      limit_mode: "unlimited",
      max_requests: null,
      window_days: null,
    };
    const server = serve(
      { ...builtInSystem, active: plugin, ready: true },
      {
        [`GET ${PERMISSIONS}/settings/server`]: () =>
          json({ settings: [other] }, 200, tagged("server-1")),
        [`PUT ${PERMISSIONS}/settings/server`]: (body) => json(body, 200, tagged("server-2")),
      },
    );
    const user = open();
    expect(await screen.findByText("New")).toBeInTheDocument();
    await choose("Access", "Allowed");
    await user.click(await screen.findByRole("button", { name: /^Save/ }));
    await waitFor(() => expect(screen.queryByText("New")).toBeNull());
    expect(server.sent(`PUT ${PERMISSIONS}/settings/server`)).toEqual([
      { settings: [other, { ...other, permission: "extra" }] },
    ]);
  });

  it("lets go of permission edits when another system takes over", async () => {
    let running: object = { ...builtInSystem, active: plugin, ready: true };
    serve(running, {
      "GET /admin/request-system": () => json(running, 200, tagged("system-1")),
      "PUT /admin/request-system": () => {
        running = builtInSystem;
        return json(running, 200, tagged("system-2"));
      },
    });
    const user = open();
    await choose("Access", "Allowed");
    expect(await screen.findByRole("button", { name: /^Save/ })).toBeInTheDocument();
    await choose("Run requests with", "Silo (built in)");
    const dialog = await screen.findByRole("alertdialog");
    await user.click(within(dialog).getByRole("button", { name: "Switch" }));
    await waitFor(() => expect(screen.queryByRole("button", { name: /^Save/ })).toBeNull());
    expect(screen.queryByText("Extra permission")).toBeNull();
  });

  it.each([
    ["saved", (body: unknown) => json(body, 200, tagged("server-2")), []],
    [
      "refused as out of date",
      () => problem("precondition_failed", 412),
      [["Couldn’t save request permissions. precondition_failed"]],
    ],
    ["failed", () => problem("internal", 500), [["Couldn’t save request permissions. internal"]]],
  ])(
    "leaves the new system's fields alone when a save is %s after a switch",
    async (_name, answer, said) => {
      let landSave = () => {};
      let landSecond = () => {};
      serveTwo({
        [`PUT ${PERMISSIONS}/settings/server`]: (body) =>
          new Promise((resolve) => (landSave = () => resolve(answer(body)))),
        [`GET ${SECOND}/settings/server`]: () =>
          new Promise((resolve) => {
            landSecond = () => resolve(json({ settings: [] }, 200, tagged("second-1")));
          }),
      });
      const user = open();
      await choose("Access", "Allowed");
      await user.click(await screen.findByRole("button", { name: /^Save/ }));
      await switchTo("Second Plugin");
      landSave();
      // The page is locked until the save has its answer.
      await waitFor(() =>
        expect(screen.getByRole("switch", { name: "Allow requests" })).toBeEnabled(),
      );
      expect(screen.queryByText("Extra permission")).toBeNull();
      landSecond();
      expect(await screen.findByText("Other permission")).toBeInTheDocument();
      expect(screen.queryByRole("alert")).toBeNull();
      expect(vi.mocked(toast.error).mock.calls).toEqual(said);
    },
  );

  it("keeps the edits of a system when a reload of the one before it ends", async () => {
    let failed = false;
    const held: { answer: Response; land: () => void }[] = [];
    serveTwo({
      [`GET ${PERMISSIONS}/settings/server`]: () => {
        if (!failed) {
          failed = true;
          return problem("internal", 500);
        }
        return new Promise((resolve) => {
          const answer = json({ settings: [] }, 200, tagged("server-2"));
          held.push({ answer, land: () => resolve(answer) });
        });
      },
    });
    open();
    fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
    await switchTo("Second Plugin");
    await choose("Access", "Allowed");
    expect(await screen.findByRole("button", { name: /^Save/ })).toBeEnabled();
    held.forEach(({ land }) => land());
    await waitFor(() => expect(held.every(({ answer }) => answer.bodyUsed)).toBe(true));
    await act(async () => {});
    expect(screen.getByRole("button", { name: /^Save/ })).toBeEnabled();
  });

  it("does not take a failed read for the built-in system", async () => {
    let answer = () => problem("internal", 500);
    serve({}, { "GET /admin/request-system": () => answer() });
    const user = open();
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    expect(screen.queryByText("Servers")).toBeNull();
    answer = () => json({ ...builtInSystem, active: plugin, ready: true }, 200, tagged("system-1"));
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByText("Extra permission")).toBeInTheDocument();
  });

  it("offers the plugin's suggestions until they are accepted", async () => {
    let accepted = false;
    const catalog = () =>
      json(
        { ...plugin, media_types: ["movie"], permissions: [extra], suggestions_accepted: accepted },
        200,
        tagged(`catalog-${accepted}`),
      );
    const server = serve(
      { ...builtInSystem, active: plugin, ready: true },
      {
        [`GET ${PERMISSIONS}`]: catalog,
        [`PUT ${PERMISSIONS}/suggestions`]: () => {
          accepted = true;
          return catalog();
        },
      },
    );
    const user = open();
    expect(await screen.findByText("Extra permission, Movies: Needs approval")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Use suggestions" }));
    await waitFor(() =>
      expect(screen.queryByRole("button", { name: "Use suggestions" })).toBeNull(),
    );
    expect(server.sent(`PUT ${PERMISSIONS}/suggestions`)).toHaveLength(1);
  });

  it("shows what keeps the plugin from taking requests, with the way to its settings", async () => {
    serve({ ...builtInSystem, active: plugin, ready: false, problem: "Add a server first." });
    open();
    expect(await screen.findByText(/Add a server first\./)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Plugin settings" })).toHaveAttribute(
      "href",
      "/admin/plugins/a.plugin",
    );
  });

  it("looks as before when no plugin can run requests", async () => {
    const server = serve({ ...builtInSystem, available: [] });
    open();
    expect(await screen.findByRole("switch", { name: "Allow requests" })).toBeInTheDocument();
    await waitFor(() => expect(server.sent("GET /admin/request-system")).toHaveLength(1));
    expect(screen.queryByText("Request system")).toBeNull();
    expect(screen.getAllByText("Servers").length).toBeGreaterThan(0);
    expect(server.sent(`GET ${PERMISSIONS}`)).toEqual([]);
  });
});
