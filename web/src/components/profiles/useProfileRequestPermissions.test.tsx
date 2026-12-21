import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  json,
  RequestTestApp,
  requestServer,
} from "@/components/requests/requestSystem.test-support";
import { useProfileRequestPermissions } from "./useProfileRequestPermissions";

vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => true }));

const plugin = { plugin_id: "a.plugin", capability_id: "requests" };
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

it("only offers a profile stricter levels, and saves them with the profile", async () => {
  const server = requestServer({
    "GET /admin/request-system": () =>
      json({ active: plugin, available: [], ready: true, share_requester_email: false }, 200, {
        ETag: '"s"',
      }),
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
  fireEvent.keyDown(await screen.findByRole("combobox", { name: "Access" }), { key: "ArrowDown" });
  expect((await screen.findAllByRole("option")).map((one) => one.textContent)).toEqual([
    "Same as the account",
    "Needs approval",
    "Off",
  ]);
  fireEvent.click(screen.getByRole("option", { name: "Needs approval" }));
  fireEvent.click(screen.getByText("Save profile"));
  await waitFor(() => expect(server.sent(`PUT ${PATH}`)).toHaveLength(1));
  expect(server.sent(`PUT ${PATH}`)[0]).toEqual({
    settings: [
      {
        permission: "extra",
        media_type: "movie",
        level: "approval",
        limit_mode: "inherit",
        max_requests: null,
        window_days: null,
      },
    ],
  });
});
