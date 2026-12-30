import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, renderHook, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { PluginInstallation } from "@/api/types";
import { v2 } from "@/api/v2/request";
import { groupMappingKeys } from "@/hooks/queries/admin/groupMapping";
import { useT } from "@/i18n";

import AdminPluginDetail from "./AdminPluginDetail";

function query<T>(data: T) {
  return {
    data,
    isLoading: false,
    isSuccess: true,
    isError: false,
    isFetching: false,
    refetch: vi.fn(),
  };
}

vi.mock("@/hooks/queries/admin/plugins", () => ({
  useAdminPluginInstallations: () => query([installation]),
  useAdminPluginCatalog: () => query([]),
  useAdminPluginProvisioningStatus: () => query([]),
  useUpdatePluginInstallation: () => ({ mutate: vi.fn(), isPending: false }),
  useApplyPluginUpdate: () => ({ mutate: vi.fn(), isPending: false }),
  useRestartPluginInstallation: () => ({ mutate: vi.fn(), isPending: false }),
  useDeletePluginInstallation: () => ({ mutate: vi.fn(), isPending: false }),
  useInstallPlugin: () => ({ mutate: vi.fn(), isPending: false }),
  useSavePluginConfig: () => ({ mutate: vi.fn(), isPending: false }),
  useTestPluginConfig: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useSavePluginAuthBinding: () => ({ mutate: vi.fn(), isPending: false }),
  useSavePluginTaskBinding: () => ({ mutate: vi.fn(), isPending: false }),
}));

vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/hooks/queries/admin/accessGroups", () => ({
  useAccessGroups: () => ({ data: [{ id: 1, name: "Free" }], isLoading: false }),
}));

const PRESENTATION = {
  display_name: "MDBList Ratings",
  summary: "Aggregated star ratings and age ratings from MDBList.",
  description_markdown: "Fills in ratings other providers leave empty.",
  setup_markdown: "Create a **free API key**, then add it below. <script>alert(1)</script>",
  homepage_url: "",
  source_url: "https://github.com/Silo-Server/silo-plugin-metadata-mdblist",
  support_url: "",
  changelog_url: "https://github.com/Silo-Server/silo-plugin-metadata-mdblist/releases",
  publisher_name: "Silo",
  publisher_url: "",
  license_spdx: "AGPL-3.0-only",
};

const INSTALLATION: PluginInstallation = {
  id: 7,
  repository_id: 1,
  plugin_id: "silo.mdblist",
  version: "0.1.0",
  install_path: "/plugins/mdblist",
  enabled: true,
  runtime: { resident: false, state: "stopped", restart_count: 0 },
  source_kind: "silo",
  repository_name: "Silo plugins",
  updates_paused: false,
  connection_check_supported: true,
  presentation: PRESENTATION,
  capabilities: [{ type: "metadata_provider.v1", id: "mdblist", display_name: "MDBList" }],
  global_config_schema: [
    {
      key: "account",
      title: "MDBList Account",
      description: "MDBList API key.",
      json_schema: "{}",
      required: true,
    },
  ],
  user_config_schema: [],
  routes: [],
  assets: [],
  global_configs: [],
  auth_bindings: [],
  task_bindings: [],
  update_policy: "auto",
  signature: { state: "unknown" },
  created_at: "2026-09-14T10:00:00Z",
};

const SIGN_IN_INSTALLATION = {
  ...INSTALLATION,
  capabilities: [{ type: "auth_provider.v1", id: "oidc", display_name: "authentik" }],
} as PluginInstallation;

let installation = INSTALLATION;
beforeEach(() => {
  installation = INSTALLATION;
});

function renderPage(client = new QueryClient()) {
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/admin/plugins/silo.mdblist"]}>
        <Routes>
          <Route path="/admin/plugins/:pluginId" element={<AdminPluginDetail />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("AdminPluginDetail", () => {
  it("renders setup Markdown as text, never as HTML", () => {
    const { container } = renderPage();
    expect(screen.getByText("free API key").tagName).toBe("STRONG");
    expect(container.querySelector("script")).toBeNull();
    expect(screen.getByText(/<script>alert\(1\)<\/script>/)).toBeInTheDocument();
  });

  describe("uninstalling a sign-in plugin", () => {
    const mapping = { state: "on", fallback_access_group_id: "1", rules: [] };
    // Read from the catalog, so a wording change there doesn't fail this test.
    const keepLinks = () =>
      renderHook(() => useT()).result.current("web.admin.plugins.detail.uninstallKeepLinks", {
        name: "authentik",
      });
    const unknown = /couldn’t check how many accounts/;

    async function openUninstall() {
      const user = userEvent.setup();
      installation = SIGN_IN_INSTALLATION;
      const client = new QueryClient();
      // What an earlier visit read.
      client.setQueryData(groupMappingKeys.mapping(7), {
        mapping: { ...mapping, linked_accounts: 9, release_accounts: 8 },
        etag: "",
      });
      renderPage(client);
      await user.click(screen.getByRole("button", { name: "More actions" }));
      await user.click(await screen.findByRole("menuitem", { name: /Uninstall/ }));
      const dialog = await screen.findByRole("alertdialog");
      await waitFor(() =>
        expect(within(dialog).getByRole("button", { name: "Uninstall plugin" })).toBeEnabled(),
      );
      return dialog;
    }

    it("says how many accounts lose their link and how to keep it", async () => {
      vi.mocked(v2).mockResolvedValue({
        ...mapping,
        linked_accounts: 6,
        release_accounts: 4,
      } as never);
      const dialog = await openUninstall();
      expect(dialog).toHaveTextContent("6 accounts lose their link to authentik");
      expect(dialog).toHaveTextContent("4 accounts move to Free now");
      expect(dialog).toHaveTextContent(keepLinks());
      expect(dialog).not.toHaveTextContent(unknown);
    });

    it.each([
      ["an older server leaves the counts out", () => Promise.resolve(mapping)],
      ["the read fails", () => Promise.reject(new Error("offline"))],
    ])("says the counts are unknown when %s", async (_case, answer) => {
      vi.mocked(v2).mockImplementation(answer as never);
      const dialog = await openUninstall();
      expect(dialog).toHaveTextContent(unknown);
      expect(dialog).toHaveTextContent(keepLinks());
      expect(dialog).not.toHaveTextContent(/lose their link|accounts move/);
    });
  });
});
