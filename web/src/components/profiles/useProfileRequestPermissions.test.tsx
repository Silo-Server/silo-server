import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  json,
  RequestTestApp,
  requestServer,
  systemStatus,
} from "@/components/requests/requestSystem.test-support";
import { useProfileRequestPermissions } from "./useProfileRequestPermissions";

const PATH = "/profiles/child/request-permissions/a.plugin/requests";

function Editor() {
  const permissions = useProfileRequestPermissions("child");
  return (
    <>
      {permissions.section}
      <button onClick={() => void permissions.save()}>Save profile</button>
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

function open() {
  const server = requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    [`GET ${PATH}`]: () =>
      json(
        {
          permissions: [
            { key: "extra", shared: false, name: "Extra", description: "", media_types: ["movie"] },
          ],
          settings: [],
        },
        200,
        { ETag: '"p1"' },
      ),
    [`PUT ${PATH}`]: (body) =>
      json({ permissions: [], ...(body as object) }, 200, { ETag: '"p2"' }),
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
