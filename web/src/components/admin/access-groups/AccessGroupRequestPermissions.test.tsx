import { useQueryClient } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  json,
  problem,
  RequestTestApp,
  requestServer,
} from "@/components/requests/requestSystem.test-support";
import { adminKeys } from "@/hooks/queries/keys";
import {
  AccessGroupRequestPermissions,
  useGroupRequestPermissions,
} from "./AccessGroupRequestPermissions";

const plugin = (id: string) => ({ plugin_id: id, capability_id: "requests" });
const path = (id: string) => `/admin/request-permissions/${id}/requests`;
const tagged = (etag: string) => ({ ETag: `"${etag}"` });

function system(active: ReturnType<typeof plugin> | null) {
  return json(
    { active, share_requester_email: false, ready: active !== null, available: [] },
    200,
    tagged("system"),
  );
}

/** One plugin's permission, which no scope has set yet. */
function permissionRoutes(id: string, name: string) {
  const permission = {
    key: "extra",
    shared: false,
    name,
    description: "",
    media_types: ["movie"],
    suggested: "off",
  };
  const settings = () => json({ settings: [] }, 200, tagged(`${id}-settings`));
  return {
    [`GET ${path(id)}`]: () =>
      json(
        {
          ...plugin(id),
          media_types: ["movie"],
          permissions: [permission],
          suggestions_accepted: true,
        },
        200,
        tagged(`${id}-catalog`),
      ),
    [`GET ${path(id)}/settings/server`]: settings,
    [`GET ${path(id)}/settings/groups/1`]: settings,
  };
}

const setting = {
  permission: "extra",
  media_type: "movie",
  limit_mode: "inherit",
  max_requests: null,
  window_days: null,
};

function Editor() {
  const staged = useGroupRequestPermissions(1, undefined);
  const [saved, setSaved] = useState<boolean>();
  const client = useQueryClient();
  return (
    <>
      <AccessGroupRequestPermissions staged={staged} />
      <button onClick={() => void staged.save().then(setSaved)}>Save group</button>
      <output>{saved === undefined ? "" : saved ? "Saved" : "Not saved"}</output>
      <button
        onClick={() => void client.invalidateQueries({ queryKey: adminKeys.requestSystem() })}
      >
        Read the system again
      </button>
    </>
  );
}

function open(routes: Parameters<typeof requestServer>[0]) {
  requestServer({
    ...permissionRoutes("a.plugin", "First permission"),
    ...permissionRoutes("b.plugin", "Second permission"),
    ...routes,
  });
  render(
    <RequestTestApp>
      <Editor />
    </RequestTestApp>,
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

it("says when it can't tell what runs requests, and looks again", async () => {
  let answer = () => problem("internal", 500);
  open({ "GET /admin/request-system": () => answer() });
  expect(await screen.findByRole("alert")).toBeInTheDocument();
  answer = () => system(plugin("a.plugin"));
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(await screen.findByText("First permission")).toBeInTheDocument();
  expect(screen.queryByRole("alert")).toBeNull();
});

async function choose(label: string) {
  fireEvent.keyDown(await screen.findByRole("combobox", { name: "Access" }), { key: "ArrowDown" });
  fireEvent.click(await screen.findByRole("option", { name: label }));
}

it("ends a conflict when the page follows the server before the reload is done", async () => {
  let land: (() => void) | undefined;
  let reloading = false;
  const answered = permissionRoutes("a.plugin", "First permission")[`GET ${path("a.plugin")}`]!;
  open({
    "GET /admin/request-system": () => system(plugin("a.plugin")),
    [`GET ${path("a.plugin")}`]: () =>
      reloading ? new Promise((resolve) => (land = () => resolve(answered()))) : answered(),
    [`PUT ${path("a.plugin")}/settings/groups/1`]: () => problem("precondition_failed", 412),
    [`GET ${path("a.plugin")}/settings/groups/1`]: () =>
      json(
        { settings: reloading ? [{ ...setting, level: "approval" }] : [] },
        200,
        tagged(reloading ? "newer" : "first"),
      ),
  });
  await choose("Allowed");
  fireEvent.click(screen.getByText("Save group"));
  await screen.findByText("Not saved");
  await choose("Use server default");
  reloading = true;
  fireEvent.click(screen.getByRole("button", { name: /^Reload/ }));
  // The settings are there first, and the fields, without edits, show them.
  await waitFor(() =>
    expect(screen.getByRole("combobox", { name: "Access" })).toHaveTextContent("Needs approval"),
  );
  expect(land).toBeDefined();
  land!();
  await waitFor(() => expect(screen.queryByRole("button", { name: /^Reload/ })).toBeNull());
});

it("keeps edits made while a reload is on its way", async () => {
  let land: (() => void) | undefined;
  let refused = false;
  open({
    "GET /admin/request-system": () => system(plugin("a.plugin")),
    [`PUT ${path("a.plugin")}/settings/groups/1`]: () => {
      refused = true;
      return problem("precondition_failed", 412);
    },
    [`GET ${path("a.plugin")}/settings/groups/1`]: () => {
      const answer = json({ settings: [] }, 200, tagged(refused ? "newer" : "first"));
      if (!refused) return answer;
      return new Promise((resolve) => (land = () => resolve(answer)));
    },
  });
  await choose("Allowed");
  fireEvent.click(screen.getByText("Save group"));
  await screen.findByText("Not saved");
  fireEvent.click(await screen.findByRole("button", { name: /^Reload/ }));
  await choose("Off");
  await waitFor(() => expect(land).toBeDefined());
  land!();
  await act(async () => {});
  expect(screen.getByRole("combobox", { name: "Access" })).toHaveTextContent("Off");
  // They are still out of date, so the reload is still offered, and it works.
  fireEvent.click(screen.getByRole("button", { name: /^Reload/ }));
  await waitFor(() => {
    land!();
    expect(screen.getByRole("combobox", { name: "Access" })).not.toHaveTextContent("Off");
  });
  expect(screen.queryByRole("button", { name: /^Reload/ })).toBeNull();
});

it.each([
  ["another plugin", plugin("b.plugin"), "internal", 500],
  ["another plugin", plugin("b.plugin"), "precondition_failed", 412],
  ["the built-in system", null, "internal", 500],
])("says that a save failed after %s took over", async (_name, next, type, status) => {
  let running: ReturnType<typeof plugin> | null = plugin("a.plugin");
  let fail = () => {};
  open({
    "GET /admin/request-system": () => system(running),
    [`PUT ${path("a.plugin")}/settings/groups/1`]: () =>
      new Promise((resolve) => (fail = () => resolve(problem(type, status)))),
  });
  await choose("Allowed");
  fireEvent.click(screen.getByText("Save group"));
  running = next;
  fireEvent.click(screen.getByText("Read the system again"));
  await waitFor(() => expect(screen.queryByText("First permission")).toBeNull());
  if (next) await screen.findByText("Second permission");
  fail();
  expect(await screen.findByText("Not saved")).toBeInTheDocument();
  expect(screen.getByRole("alert")).toHaveTextContent("Couldn’t save request permissions.");
});
