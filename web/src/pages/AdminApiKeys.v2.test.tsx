// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { v2, V2ProblemError } from "@/api/v2/request";
import AdminApiKeys from "./AdminApiKeys";
vi.mock("@/lib/clipboard", () => ({ copyTextToClipboard: vi.fn() }));
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => ({
    accessToken: "test",
    authContextVersion: 1,
    serverOrigin: "",
    profileId: "owner",
    profileToken: null,
  }),
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: { id: 2 }, profile: { id: "owner" } }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({
    data: [{ id: 2, username: "Admin", is_owner: false }],
    isPending: false,
    isError: false,
  }),
}));
const row = {
  id: "7",
  user_id: "2",
  label: "Automation",
  key_prefix: "sa_12345678",
  rate_tier: "standard",
  scopes: [],
  created_at: "2026-01-01T00:00:00.000Z",
  username: "Admin",
};
function reply(options: unknown, body: unknown, headers: Record<string, string> = {}) {
  (options as { onResponse?: (r: Response) => void }).onResponse?.(new Response(null, { headers }));
  return Promise.resolve(body) as never;
}
function baseline(op: string, options: unknown) {
  if (op.endsWith("/capabilities"))
    return reply(options, {
      available: true,
      guarded_configuration: true,
      scopes: [
        { name: "admin:monitor:read", description: "Monitor the server read-only." },
        { name: "libraries:read", description: "Discover libraries." },
      ],
      rate_tiers: ["standard", "elevated"],
    });
  if (op === "GET /api/v2/admin/api-keys")
    return reply(options, { items: [row], page: { has_more: false } });
  if (op === "GET /api/v2/admin/api-keys/{id}") return reply(options, row, { ETag: '"initial"' });
  throw new Error(op);
}
function mount() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: 3 } },
  });
  const tree = () => (
    <QueryClientProvider client={client}>
      <AdminApiKeys />
    </QueryClientProvider>
  );
  const view = render(tree());
  return { client, ...view, refresh: () => view.rerender(tree()) };
}
class MockResizeObserver implements ResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}
beforeEach(() => {
  HTMLElement.prototype.scrollIntoView = vi.fn();
  vi.stubGlobal("ResizeObserver", MockResizeObserver);
  vi.mocked(v2).mockImplementation(baseline);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});
it("clears creation-only secret and mutation data on close", async () => {
  vi.mocked(v2).mockImplementation((op, options) =>
    op === "POST /api/v2/admin/api-keys"
      ? reply(
          options,
          { ...row, key: "creation-only-secret" },
          { Location: "/api/v2/admin/api-keys/7" },
        )
      : baseline(op, options),
  );
  const { client } = mount();
  await screen.findByText("Automation");
  expect(screen.getByText("sa_12345678…")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: /Copy API key/ })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Create Key" }));
  fireEvent.change(screen.getByLabelText("Label"), { target: { value: "New" } });
  fireEvent.click(screen.getByRole("button", { name: "Create" }));
  await screen.findByText("creation-only-secret");
  await waitFor(() =>
    expect(
      JSON.stringify(
        client
          .getMutationCache()
          .getAll()
          .map((m) => m.state.data),
      ),
    ).not.toContain("creation-only-secret"),
  );
  fireEvent.click(screen.getByRole("button", { name: "Close" }));
  expect(screen.queryByText("creation-only-secret")).toBeNull();
  expect(
    JSON.stringify(
      client
        .getQueryCache()
        .getAll()
        .map((q) => q.state.data),
    ),
  ).not.toContain("creation-only-secret");
});
it("preserves tier draft on412 and changes tag only after explicit reload", async () => {
  let reads = 0;
  vi.mocked(v2).mockImplementation((op, options) => {
    if (op === "GET /api/v2/admin/api-keys/{id}")
      return reply(options, row, { ETag: ++reads === 1 ? '"initial"' : '"reloaded"' });
    if (op === "PUT /api/v2/admin/api-keys/{id}/tier")
      return Promise.reject(
        new V2ProblemError(
          "update",
          {
            type: "https://example.invalid/precondition_failed",
            title: "Changed",
            status: 412,
            detail: "Changed",
            instance: "test",
          },
          null,
          '"conflict"',
        ),
      );
    return baseline(op, options);
  });
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Edit rate limit for Automation" }));
  await screen.findByRole("dialog");
  fireEvent.click(screen.getByRole("combobox", { name: "New rate limit" }));
  fireEvent.click(await screen.findByRole("option", { name: "Elevated" }));
  fireEvent.click(screen.getByRole("button", { name: "Save rate limit" }));
  await screen.findByRole("alert");
  expect(screen.getByRole("combobox", { name: "New rate limit" }).textContent).toContain(
    "Elevated",
  );
  const writes = () =>
    vi.mocked(v2).mock.calls.filter(([op]) => op === "PUT /api/v2/admin/api-keys/{id}/tier");
  expect(writes()).toHaveLength(1);
  expect(writes()[0]![1]).toMatchObject({
    headers: { "If-Match": '"initial"' },
    body: { rate_tier: "elevated" },
    retryAuthentication: false,
  });
  fireEvent.click(screen.getByRole("button", { name: "Reload current key" }));
  await waitFor(() =>
    expect(
      (screen.getByRole("button", { name: "Save rate limit" }) as HTMLButtonElement).disabled,
    ).toBe(false),
  );
  expect(screen.getByRole("combobox", { name: "New rate limit" }).textContent).toContain(
    "Elevated",
  );
  fireEvent.click(screen.getByRole("button", { name: "Save rate limit" }));
  await waitFor(() => expect(writes()).toHaveLength(2));
  expect(writes()[1]![1]).toMatchObject({ headers: { "If-Match": '"reloaded"' } });
});

const CREATED_KEY = "silo_created_key_9876543210";

it("sends only the chosen scopes and never an empty scoped key", async () => {
  vi.mocked(v2).mockImplementation((op, options) =>
    op === "POST /api/v2/admin/api-keys"
      ? reply(options, { ...row, key: CREATED_KEY }, { Location: "/api/v2/admin/api-keys/7" })
      : baseline(op, options),
  );
  mount();
  await userEvent.click(await screen.findByRole("button", { name: /Create Key/ }));
  await userEvent.type(screen.getByLabelText("Label"), "Monitor");
  await userEvent.click(screen.getByRole("radio", { name: /Selected scopes/ }));
  // An empty scope list is a full-access key on the server.
  expect(screen.getByRole("button", { name: "Create" })).toBeDisabled();
  await userEvent.click(screen.getByRole("checkbox", { name: "admin:monitor:read" }));
  await userEvent.click(screen.getByRole("button", { name: "Create" }));
  await screen.findByText(CREATED_KEY);
  const posts = vi.mocked(v2).mock.calls.filter(([op]) => op === "POST /api/v2/admin/api-keys");
  expect(posts).toHaveLength(1);
  expect(posts[0]![1]).toMatchObject({
    body: { label: "Monitor", scopes: ["admin:monitor:read"] },
  });
});
