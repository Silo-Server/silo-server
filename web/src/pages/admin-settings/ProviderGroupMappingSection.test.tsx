// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { PluginInstallation } from "@/api/types";
import { v2 } from "@/api/v2/request";
import type { GroupMapping } from "@/hooks/queries/admin/groupMapping";

import { ProviderGroupMappingSection } from "./ProviderGroupMappingSection";

vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/hooks/queries/admin/accessGroups", () => ({
  useAccessGroups: () => ({
    data: [
      { id: 1, name: "Free", is_default: true },
      { id: 2, name: "Gold", is_default: false },
    ],
  }),
}));

const installation = {
  id: 5,
  plugin_id: "silo.auth.oidc",
  capabilities: [{ type: "auth_provider.v1", id: "oidc", display_name: "authentik" }],
} as unknown as PluginInstallation;

// The v2 brand only marks decoded responses; the mock answers with plain data.
const mapping = {
  supported: true,
  provider_active: true,
  state: "on",
  fallback_access_group_id: "1",
  source: "oidc:abc",
  current_source: "oidc:abc",
  rules: [{ provider_group_id: "patreon_gold", provider_group_name: "Gold", access_group_id: "2" }],
  seen_groups: [],
  managed_accounts: 5,
  release_accounts: 3,
  pinned_accounts: 1,
} as unknown as GroupMapping;

const v2Mock = vi.mocked(v2);

function renderSection() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <ProviderGroupMappingSection installation={installation} />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  v2Mock.mockImplementation((async (
    key: string,
    options: { onResponse?: (r: Response) => void },
  ) => {
    options?.onResponse?.(new Response(null, { headers: { ETag: '"m1"' } }));
    if (key === "GET /api/v2/admin/plugins/installations/{id}/group-mapping") return mapping;
    if (key === "PUT /api/v2/admin/plugins/installations/{id}/group-mapping")
      return { ...mapping, state: "off", managed_accounts: 0 };
    if (key === "GET /api/v2/admin/plugins/installations/{id}/group-mapping/accounts")
      return {
        items: [
          {
            id: "9",
            username: "kept",
            access_group_id: "2",
            pinned: true,
            groups: [],
            groups_seen_at: null,
            expected_access_group_id: "1",
            reason: "no_match",
          },
        ],
        page: { has_more: false },
      };
    if (key === "POST /api/v2/admin/plugins/installations/{id}/group-mapping/adopt")
      return { adopted: 1 };
    throw new Error(`unexpected ${key}`);
  }) as never);
});

afterEach(() => {
  cleanup();
  v2Mock.mockReset();
});

describe("ProviderGroupMappingSection", () => {
  it("asks before turning the rules off, then saves with the read ETag", async () => {
    const user = userEvent.setup();
    renderSection();
    await user.click(await screen.findByRole("switch"));
    await user.click(screen.getByRole("button", { name: /save/i }));

    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(/3 accounts move to Free now/)).toBeTruthy();
    expect(v2Mock).not.toHaveBeenCalledWith(
      "PUT /api/v2/admin/plugins/installations/{id}/group-mapping",
      expect.anything(),
    );

    await user.click(within(dialog).getByRole("button", { name: /turn off/i }));
    await waitFor(() =>
      expect(v2Mock).toHaveBeenCalledWith(
        "PUT /api/v2/admin/plugins/installations/{id}/group-mapping",
        expect.objectContaining({
          headers: { "If-Match": '"m1"' },
          body: expect.objectContaining({ enabled: false, fallback_access_group_id: "1" }),
        }),
      ),
    );
  });

  it("gives no count when the fallback group changes in the same save", async () => {
    // jsdom has none, and the open group list calls it.
    HTMLElement.prototype.scrollIntoView = () => {};
    const user = userEvent.setup();
    renderSection();
    await user.click(await screen.findByRole("switch"));
    screen.getByRole("combobox", { name: "Fallback group" }).focus();
    await user.keyboard("{Enter}");
    await user.click(await screen.findByRole("option", { name: "Gold" }));
    await user.click(screen.getByRole("button", { name: /save/i }));

    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("couldn’t check how many accounts this affects");
    expect(dialog).not.toHaveTextContent(/accounts? moves? to/);
  });

  it("hands over only the accounts the administrator ticks", async () => {
    const user = userEvent.setup();
    renderSection();
    await user.click(await screen.findByRole("button", { name: /choose accounts/i }));
    const dialog = await screen.findByRole("dialog");
    const handOver = within(dialog).getByRole("button", { name: /hand over/i });
    expect(handOver).toHaveProperty("disabled", true);

    await user.click(await within(dialog).findByRole("checkbox"));
    await user.click(within(dialog).getByRole("button", { name: /hand over 1 account/i }));
    await waitFor(() =>
      expect(v2Mock).toHaveBeenCalledWith(
        "POST /api/v2/admin/plugins/installations/{id}/group-mapping/adopt",
        expect.objectContaining({ body: { user_ids: ["9"] } }),
      ),
    );
  });
});
