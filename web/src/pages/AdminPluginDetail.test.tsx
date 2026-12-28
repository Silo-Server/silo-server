import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { describe, expect, it, vi } from "vitest";

import type { PluginInstallation } from "@/api/types";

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
  useAdminPluginInstallations: () => query([INSTALLATION]),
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

function renderPage() {
  return render(
    <QueryClientProvider client={new QueryClient()}>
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
});
