import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";

import { V2ProblemError } from "@/api/v2/request";
import InviteCodesTab from "./InviteCodesTab";

const mocks = vi.hoisted(() => ({ v2: vi.fn(), groups: vi.fn() }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));
vi.mock("@/hooks/queries/admin/accessGroups", () => ({
  accessGroupsKey: () => ["accessGroups"],
  useAccessGroups: mocks.groups,
}));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: undefined }),
}));

const LIST = "GET /api/v2/admin/invite-codes";
const CAPABILITIES = "GET /api/v2/admin/invite-codes/capabilities";
const CREATE = "POST /api/v2/admin/invite-codes";
const UPDATE = "PUT /api/v2/admin/invite-codes/{id}";

const guestsCode = {
  id: "5",
  code: "GUESTS2026",
  label: "",
  max_uses: 5,
  use_count: 0,
  enabled: true,
  access_group_id: "2",
  created_at: "2026-01-01T00:00:00Z",
};
const loaded = {
  data: [
    { id: 1, name: "Family", is_default: true },
    { id: 2, name: "Guests", is_default: false },
  ],
  errorUpdateCount: 0,
  isFetching: false,
};
let update: () => Promise<unknown>;
let capabilities: () => Promise<unknown>;

beforeEach(() => {
  Element.prototype.hasPointerCapture ??= () => false;
  Element.prototype.scrollIntoView ??= () => {};
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  update = () => Promise.resolve({});
  capabilities = () => Promise.resolve({ access_group_assignment: true });
  mocks.groups.mockReturnValue(loaded);
  mocks.v2.mockReset().mockImplementation((operation: string) => {
    if (operation === LIST) return Promise.resolve({ items: [guestsCode] });
    if (operation === CAPABILITIES) return capabilities();
    if (operation === UPDATE) return update();
    return Promise.resolve({});
  });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function renderTab() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <InviteCodesTab />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

function sentBody(operation: string) {
  return mocks.v2.mock.calls.filter(([name]) => name === operation).at(-1)?.[1].body;
}

async function pickGroup(name: string) {
  await userEvent.click(screen.getByRole("combobox", { name: "Access group" }));
  await userEvent.click(screen.getByRole("option", { name }));
}

it("creates a code in the chosen group, and names no group for the default", async () => {
  renderTab();
  await screen.findByText("Guests");
  await userEvent.click(screen.getByRole("button", { name: "Create code" }));
  await userEvent.click(screen.getByRole("button", { name: "Create" }));
  await waitFor(() => expect(sentBody(CREATE)).toBeDefined());
  expect(sentBody(CREATE)).not.toHaveProperty("access_group_id");
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

  mocks.v2.mockClear();
  await userEvent.click(screen.getByRole("button", { name: "Create code" }));
  await pickGroup("Guests");
  await userEvent.click(screen.getByRole("button", { name: "Create" }));
  await waitFor(() => expect(sentBody(CREATE)).toMatchObject({ access_group_id: "2" }));
});

async function openChangeDialog() {
  await userEvent.click(await screen.findByRole("button", { name: /Change access group/ }));
  return screen.getByRole("dialog");
}

async function saveRefused(dialog: HTMLElement) {
  await pickGroup("Family (default)");
  await userEvent.click(within(dialog).getByRole("button", { name: "Save" }));
  await within(dialog).findByText("refused by the server");
}

it("clears a code's group with null, and drops a refusal once the choice changes", async () => {
  update = () => Promise.reject(new Error("refused by the server"));
  renderTab();
  const dialog = await openChangeDialog();
  await saveRefused(dialog);
  expect(sentBody(UPDATE)).toEqual({ access_group_id: null });
  await pickGroup("Guests");
  expect(within(dialog).queryByText("refused by the server")).not.toBeInTheDocument();
});

it("says that the chosen group no longer exists", async () => {
  update = () =>
    Promise.reject(
      new V2ProblemError(UPDATE, {
        type: "https://siloserver.org/problems/validation_failed",
        title: "Validation failed",
        status: 422,
        detail: "The request did not pass validation; see errors.",
        errors: [
          {
            location: "body.access_group_id",
            code: "invalid",
            detail: "Access group does not exist.",
          },
        ],
      } as never),
    );
  renderTab();
  const dialog = await openChangeDialog();
  await pickGroup("Family (default)");
  await userEvent.click(within(dialog).getByRole("button", { name: "Save" }));
  expect(await within(dialog).findByText("Access group does not exist.")).toBeInTheDocument();
});

it("reopens on the code's own group, without the last refusal", async () => {
  update = () => Promise.reject(new Error("refused by the server"));
  renderTab();
  await saveRefused(await openChangeDialog());
  await userEvent.keyboard("{Escape}");
  const dialog = await openChangeDialog();
  expect(within(dialog).queryByText("refused by the server")).not.toBeInTheDocument();
  expect(within(dialog).getByRole("combobox")).toHaveTextContent("Guests");
});

it("stays open while a group change is being saved", async () => {
  let answer = (_: unknown) => {};
  update = () => new Promise((resolve) => (answer = resolve));
  renderTab();
  const dialog = await openChangeDialog();
  await pickGroup("Family (default)");
  await userEvent.click(within(dialog).getByRole("button", { name: "Save" }));
  await userEvent.keyboard("{Escape}");
  expect(screen.getByRole("dialog")).toBeInTheDocument();
  answer({});
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
});

it("never shows a group whose name failed to load as the default, and still creates codes", async () => {
  // A retry after the failure is running, so React Query reports loading.
  mocks.groups.mockReturnValue({
    data: undefined,
    isError: false,
    errorUpdateCount: 1,
    isFetching: true,
  });
  renderTab();
  expect(await screen.findByText("Group name unavailable")).toBeInTheDocument();
  expect(screen.getByRole("alert")).toBeInTheDocument();
  expect(screen.queryByText(/default/i)).not.toBeInTheDocument();
  await userEvent.click(screen.getByRole("button", { name: "Create code" }));
  await userEvent.click(screen.getByRole("button", { name: "Create" }));
  await waitFor(() => expect(sentBody(CREATE)).toBeDefined());
  expect(sentBody(CREATE)).not.toHaveProperty("access_group_id");
});

it("warns when it can't tell whether codes take a group, and offers the groups after a retry", async () => {
  capabilities = () => Promise.reject(new Error("unavailable"));
  renderTab();
  await userEvent.click(await screen.findByRole("button", { name: "Create code" }));
  const dialog = screen.getByRole("dialog");
  expect(await within(dialog).findByRole("alert")).toHaveTextContent(/will use the default group/);
  capabilities = () => Promise.resolve({ access_group_assignment: true });
  await userEvent.click(within(dialog).getByRole("button", { name: "Retry" }));
  expect(await within(dialog).findByRole("combobox")).toBeEnabled();
  expect(within(dialog).queryByRole("alert")).not.toBeInTheDocument();
});

it("holds back creating a code until it knows whether codes take a group", async () => {
  let answer = (_: unknown) => {};
  capabilities = () => new Promise((resolve) => (answer = resolve));
  renderTab();
  await userEvent.click(await screen.findByRole("button", { name: "Create code" }));
  const dialog = screen.getByRole("dialog");
  expect(within(dialog).getByRole("combobox")).toBeDisabled();
  expect(within(dialog).getByRole("button", { name: "Create" })).toBeDisabled();
  // A server without the feature: no picker, and codes can be created.
  answer({});
  await waitFor(() => expect(within(dialog).getByRole("button", { name: "Create" })).toBeEnabled());
  expect(within(dialog).queryByRole("combobox")).not.toBeInTheDocument();
});
