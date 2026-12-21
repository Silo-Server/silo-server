import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { adminKeys } from "@/hooks/queries/keys";
import { RequestVersionPolicyFields } from "./RequestVersionPolicyFields";

vi.mock("@/hooks/queries/admin/plugins", () => ({
  useAdminPluginInstallations: () => ({
    data: [
      {
        id: 1,
        plugin_id: "desk",
        enabled: true,
        capabilities: [
          {
            id: "orders",
            type: "request_router.v1",
            request_router: { fulfillment_revision: 1, supports_results: true },
          },
        ],
      },
    ],
  }),
}));

it("edits one result grant shared by two servers without dropping a hidden rule", async () => {
  const client = new QueryClient();
  client.setQueryData([...adminKeys.requestsRoot(), "capabilities"], {
    integration_descriptions: true,
    available: true,
    guarded_configuration: true,
  });
  client.setQueryData(adminKeys.requestRouting(), { plan_movies: true, mode: "advanced" });
  client.setQueryData(
    adminKeys.requestIntegrations(),
    ["East", "West"].map((name) => ({
      name,
      id: name,
      plugin_id: "desk",
      installation_id: 1,
      capability_id: "orders",
      enabled: true,
      supported_media_types: ["movie"],
    })),
  );
  vi.stubGlobal("fetch", async () =>
    Response.json({
      media_types: ["movie"],
      variants: [{ id: "dub", label: "French dub", result_ref: "result-dub", requestable: true }],
    }),
  );
  const onChange = vi.fn();
  const policy = { results: { "result-dub": { allowed: true }, offline: { allowed: false } } };
  try {
    render(
      <QueryClientProvider client={client}>
        <RequestVersionPolicyFields policy={policy} onChange={onChange} />
      </QueryClientProvider>,
    );
    const access = await screen.findByRole("combobox", { name: /French dub.*Allow requests/ });
    expect(access).toHaveAccessibleName(/East/);
    expect(screen.queryByRole("combobox", { name: /4K.*Allow requests/ })).toBeNull();
    expect(screen.queryByText("result-dub")).toBeNull();
    HTMLElement.prototype.scrollIntoView ??= () => {};
    fireEvent.keyDown(access, { key: "ArrowDown" });
    fireEvent.click(await screen.findByRole("option", { name: "Inherit" }));
    expect(onChange).toHaveBeenCalledWith({ results: { offline: { allowed: false } } });
  } finally {
    vi.unstubAllGlobals();
  }
});
