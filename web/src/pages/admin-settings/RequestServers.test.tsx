import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, fireEvent } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { Dialog, DialogContent } from "@/components/ui/dialog";
import { RequestServerEditor } from "./RequestServers";

const describeConnection = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/adminRequests", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/adminRequests")>()),
  describeRequestIntegrationV2: describeConnection,
}));

it("can still save when an admin undoes a draft change before its probe starts", async () => {
  describeConnection.mockResolvedValue({
    display_name: "Desk",
    media_types: ["movie"],
    variants: [{ id: "ticket", label: "Manual order" }],
    suggested_config: {},
  });
  renderEditor();
  await screen.findByText("Manual order");
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Library" } });
  const url = screen.getByLabelText("URL (optional)");
  fireEvent.change(url, { target: { value: "http://other.test" } });
  fireEvent.change(url, { target: { value: "" } });
  await screen.findByText("Manual order");
  expect(screen.getByRole("button", { name: "Add server" })).toBeEnabled();
});

it("offers only the roles each server field allows and starts every new permission locked", async () => {
  const profile = { key: "profile", label: "Profile", control: "SELECT" };
  const folder = { key: "folder", label: "Folder", control: "SELECT" };
  describeConnection.mockResolvedValue({
    display_name: "Desk",
    media_types: ["movie"],
    variants: [],
    suggested_config: {},
    requester_fields: [profile],
    approver_fields: [profile, folder],
  });
  renderEditor();
  const control = await screen.findByRole("combobox", { name: "Folder" });
  expect(control).toHaveTextContent("Locked");
  HTMLElement.prototype.scrollIntoView ??= () => {};
  fireEvent.keyDown(control, { key: "ArrowDown" });
  expect(await screen.findByRole("option", { name: "Approver" })).toBeVisible();
  expect(screen.queryByRole("option", { name: "Requester" })).toBeNull();
  expect(screen.queryByRole("option", { name: "Both" })).toBeNull();
});

function renderEditor() {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <Dialog open>
        <DialogContent>
          <RequestServerEditor
            source={null}
            installations={[
              {
                installationID: 1,
                pluginID: "desk",
                capability: {
                  type: "request_router.v1",
                  id: "orders",
                  display_name: "Desk",
                  request_router: {
                    api_key_optional: true,
                    base_url_optional: true,
                    fulfillment_revision: 1,
                  },
                },
              },
            ]}
            routes={[]}
            servers={[]}
            standard
            onDone={() => {}}
          />
        </DialogContent>
      </Dialog>
    </QueryClientProvider>,
  );
}
