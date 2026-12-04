// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";

import type { AccessGroup } from "@/api/types";
import { v2 } from "@/api/v2/request";

import { AccessGroupManagement } from "./AccessGroupManagement";

vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/hooks/queries/admin/plugins", () => ({
  useAdminPluginInstallations: () => ({ data: [] }),
}));

const groups = [{ id: 2, name: "Gold" }] as unknown as AccessGroup[];
const v2Mock = vi.mocked(v2);

afterEach(() => {
  cleanup();
  v2Mock.mockReset();
});

it("shows a failed read with a retry instead of hiding the line", async () => {
  v2Mock.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce({
    pinned: false,
    pending: false,
    provider: {
      installation_id: "5",
      plugin_id: "silo.auth.oidc",
      managed: true,
      reason: "rule",
      expected_access_group_id: "2",
    },
  } as never);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <AccessGroupManagement userId={7} groups={groups} manageable />
    </QueryClientProvider>,
  );

  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Couldn’t load what sets this access group.",
  );
  await userEvent.click(screen.getByRole("button", { name: "Try again" }));

  expect(await screen.findByText("Set by silo.auth.oidc’s group rules: Gold.")).toBeInTheDocument();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});
