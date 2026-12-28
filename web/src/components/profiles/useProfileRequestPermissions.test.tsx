import { useQueryClient } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  json,
  problem,
  RequestTestApp,
  requestServer,
  systemStatus,
} from "@/components/requests/requestSystem.test-support";
import { requestKeys } from "@/hooks/queries/keys";
import { useProfileRequestPermissions } from "./useProfileRequestPermissions";

const PATH = "/profiles/child/request-permissions/a.plugin/requests";

function Editor() {
  const permissions = useProfileRequestPermissions("child");
  const [saved, setSaved] = useState<boolean>();
  const client = useQueryClient();
  return (
    <>
      {permissions.section}
      <button onClick={() => void permissions.save().then(setSaved)}>Save profile</button>
      <output>{saved === undefined ? "" : saved ? "Saved" : "Not saved"}</output>
      <button
        onClick={() => void client.invalidateQueries({ queryKey: requestKeys.systemStatus() })}
      >
        Read the status again
      </button>
    </>
  );
}

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
  Element.prototype.hasPointerCapture = vi.fn(() => false);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const setting = (level: string) => ({
  permission: "extra",
  media_type: "movie",
  level,
  limit_mode: "inherit",
  max_requests: null,
  window_days: null,
});

const permissions = (name: string) => () =>
  json(
    {
      permissions: [{ key: "extra", shared: false, name, description: "", media_types: ["movie"] }],
      settings: [],
    },
    200,
    { ETag: `"${name}"` },
  );

function open(routes: Parameters<typeof requestServer>[0] = {}) {
  const server = requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    [`GET ${PATH}`]: permissions("Extra"),
    [`PUT ${PATH}`]: (body) =>
      json({ permissions: [], ...(body as object) }, 200, { ETag: '"p2"' }),
    ...routes,
  });
  render(
    <RequestTestApp>
      <Editor />
    </RequestTestApp>,
  );
  return server;
}

async function choose(name: string, label: string) {
  fireEvent.keyDown(await screen.findByRole("combobox", { name }), { key: "ArrowDown" });
  fireEvent.click(await screen.findByRole("option", { name: label }));
}

it("only offers a profile stricter levels, and saves them with the profile", async () => {
  const server = open();
  fireEvent.keyDown(await screen.findByRole("combobox", { name: "Access" }), { key: "ArrowDown" });
  expect((await screen.findAllByRole("option")).map((one) => one.textContent)).toEqual([
    "Same as your account",
    "Needs approval",
    "Off",
  ]);
  fireEvent.click(screen.getByRole("option", { name: "Needs approval" }));
  fireEvent.click(screen.getByText("Save profile"));
  await waitFor(() => expect(server.sent(`PUT ${PATH}`)).toHaveLength(1));
  expect(server.sent(`PUT ${PATH}`)[0]).toEqual({ settings: [setting("approval")] });
});

it("saves a permission turned off, though its limit was left half filled in", async () => {
  const server = open();
  await choose("Limit", "Custom limit");
  await choose("Access", "Off");
  fireEvent.click(screen.getByText("Save profile"));
  await waitFor(() => expect(server.sent(`PUT ${PATH}`)).toHaveLength(1));
  expect(server.sent(`PUT ${PATH}`)[0]).toEqual({ settings: [setting("off")] });
});

it("lets go of edits when another plugin takes over", async () => {
  const SECOND = PATH.replace("a.plugin", "b.plugin");
  let running = "a.plugin";
  const server = open({
    "GET /request-system/status": () => json(systemStatus({ plugin_id: running })),
    [`GET ${SECOND}`]: permissions("Second"),
  });
  await choose("Access", "Off");
  running = "b.plugin";
  fireEvent.click(screen.getByText("Read the status again"));
  expect(await screen.findByText("Second")).toBeInTheDocument();
  expect(screen.getByRole("combobox", { name: "Access" })).toHaveTextContent(
    "Same as your account",
  );
  fireEvent.click(screen.getByText("Save profile"));
  await act(async () => {});
  expect(server.calls.filter((call) => call.route.startsWith("PUT"))).toEqual([]);
});

it.each([
  [
    "lands",
    "another plugin",
    () => json({ permissions: [], settings: [setting("off")] }, 200, { ETag: '"p2"' }),
    "Saved",
    false,
  ],
  [
    "is out of date",
    "another plugin",
    () => problem("precondition_failed", 412),
    "Not saved",
    true,
  ],
  ["fails", "another plugin", () => problem("internal", 500), "Not saved", true],
  [
    "fails",
    "a plugin with no additional permissions",
    () => problem("internal", 500),
    "Not saved",
    true,
  ],
])(
  "shows only the outcome of a save that %s after %s took over",
  async (_end, next, answer, outcome, explained) => {
    const SECOND = PATH.replace("a.plugin", "b.plugin");
    const pluginNext = next === "another plugin";
    let running = systemStatus();
    let land = () => {};
    open({
      "GET /request-system/status": () => json(running),
      [`GET ${SECOND}`]: pluginNext
        ? permissions("Second")
        : () => json({ permissions: [], settings: [] }, 200, { ETag: `"none"` }),
      [`PUT ${PATH}`]: () => new Promise((resolve) => (land = () => resolve(answer()))),
    });
    await choose("Access", "Off");
    fireEvent.click(screen.getByText("Save profile"));
    running = systemStatus({ plugin_id: "b.plugin" });
    fireEvent.click(screen.getByText("Read the status again"));
    await waitFor(() => expect(screen.queryByText("Extra")).toBeNull());
    if (pluginNext) await screen.findByText("Second");
    land();
    expect(await screen.findByText(outcome)).toBeInTheDocument();
    expect(screen.queryAllByRole("alert")).toHaveLength(explained ? 1 : 0);
    // Only the plugin whose edits were refused could be reloaded.
    expect(screen.queryByRole("button", { name: "Reload" })).toBeNull();
    const access = screen.queryByRole("combobox", { name: "Access" });
    if (pluginNext) expect(access).toHaveTextContent("Same as your account");
    else expect(access).toBeNull();
  },
);

it("keeps a reload that lands after a switch away from the other plugin's fields", async () => {
  const SECOND = PATH.replace("a.plugin", "b.plugin");
  let running = "a.plugin";
  let land: (() => void) | undefined;
  let refused = false;
  open({
    "GET /request-system/status": () => json(systemStatus({ plugin_id: running })),
    [`GET ${PATH}`]: () =>
      refused
        ? new Promise((resolve) => (land = () => resolve(permissions("Extra")())))
        : permissions("Extra")(),
    [`PUT ${PATH}`]: () => {
      refused = true;
      return problem("precondition_failed", 412);
    },
    [`GET ${SECOND}`]: permissions("Second"),
  });
  await choose("Access", "Off");
  fireEvent.click(screen.getByText("Save profile"));
  fireEvent.click(await screen.findByRole("button", { name: "Reload" }));
  await waitFor(() => expect(land).toBeDefined());
  running = "b.plugin";
  fireEvent.click(screen.getByText("Read the status again"));
  await screen.findByText("Second");
  await choose("Access", "Off");
  land!();
  await act(async () => {});
  expect(screen.getByText("Second")).toBeInTheDocument();
  expect(screen.getByRole("combobox", { name: "Access" })).toHaveTextContent("Off");
});

it("keeps edits made while a reload is on its way", async () => {
  let land: (() => void) | undefined;
  let refused = false;
  open({
    [`GET ${PATH}`]: () =>
      refused
        ? new Promise((resolve) => (land = () => resolve(permissions("Extra")())))
        : permissions("Extra")(),
    [`PUT ${PATH}`]: () => {
      refused = true;
      return problem("precondition_failed", 412);
    },
  });
  await choose("Access", "Off");
  fireEvent.click(screen.getByText("Save profile"));
  fireEvent.click(await screen.findByRole("button", { name: "Reload" }));
  await waitFor(() => expect(land).toBeDefined());
  await choose("Access", "Needs approval");
  land!();
  await act(async () => {});
  expect(screen.getByRole("combobox", { name: "Access" })).toHaveTextContent("Needs approval");
  expect(screen.getByRole("button", { name: "Reload" })).toBeInTheDocument();
});
