// @vitest-environment jsdom
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { PluginInstallation } from "@/api/types";
import { v2 } from "@/api/v2/request";

import { TurnOffSignInDialog } from "./TurnOffSignInDialog";
import { useGroupRulesOffer } from "./useSignInProviderChange";

vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/hooks/queries/admin/accessGroups", () => ({
  useAccessGroups: () => ({ data: [{ id: 1, name: "Free" }], isLoading: false }),
}));

const MAPPING = "/api/v2/admin/plugins/installations/{id}/group-mapping";
const rules = [{ provider_group_id: "gold", provider_group_name: "Gold", access_group_id: "2" }];
const installation = {
  id: 5,
  plugin_id: "silo.auth.oidc",
  capabilities: [{ type: "auth_provider.v1", id: "oidc", display_name: "authentik" }],
} as unknown as PluginInstallation;
let mapping: Record<string, unknown>;
const v2Mock = vi.mocked(v2);

beforeEach(() => {
  mapping = {
    supported: true,
    provider_active: true,
    state: "on",
    fallback_access_group_id: "1",
    source: "src",
    current_source: "src",
    rules,
    linked_accounts: 4,
    release_accounts: 3,
  };
  v2Mock.mockImplementation((async (
    _key: string,
    options: { onResponse?: (r: Response) => void },
  ) => {
    options.onResponse?.(new Response(null, { headers: { ETag: '"m7"' } }));
    return mapping;
  }) as never);
});
afterEach(() => {
  cleanup();
  v2Mock.mockReset();
});

function mount(node: React.ReactNode) {
  render(<QueryClientProvider client={new QueryClient()}>{node}</QueryClientProvider>);
}

function Offer() {
  const offer = useGroupRulesOffer(installation);
  return (
    <>
      <button onClick={() => void offer.check()}>check</button>
      {offer.dialog}
    </>
  );
}

it("names the fallback group and waits for the count before it can be confirmed", async () => {
  let answer = () => {};
  v2Mock.mockImplementation((() => new Promise((done) => (answer = () => done(mapping)))) as never);
  mount(
    <TurnOffSignInDialog
      installation={installation}
      open
      onOpenChange={vi.fn()}
      isPending={false}
      onConfirm={vi.fn()}
    />,
  );
  const confirm = screen.getByRole("button", { name: "Turn off" });
  expect(confirm).toBeDisabled();
  answer();
  expect(await screen.findByText(/3 accounts move to Free now/)).toBeInTheDocument();
  expect(confirm).toBeEnabled();
});

it("offers the saved rules again and turns them on unchanged", async () => {
  mapping = { ...mapping, state: "off", release_accounts: 0 };
  const user = userEvent.setup();
  mount(<Offer />);
  await user.click(screen.getByRole("button", { name: "check" }));
  const dialog = await screen.findByRole("alertdialog");
  await user.click(within(dialog).getByRole("button", { name: "Turn on" }));
  await waitFor(() =>
    expect(v2Mock).toHaveBeenCalledWith(
      `PUT ${MAPPING}`,
      expect.objectContaining({
        headers: { "If-Match": '"m7"' },
        body: { enabled: true, fallback_access_group_id: "1", source: "src", rules },
      }),
    ),
  );
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
});

it.each([
  ["a saved mapping with only a fallback group", { rules: [] }, true],
  ["a mapping never saved", { rules: [], source: "" }, false],
  ["rules for a group source the provider no longer uses", { current_source: "new" }, false],
])("decides whether to offer %s", async (_case, change, offered) => {
  mapping = { ...mapping, state: "off", release_accounts: 0, ...change };
  const user = userEvent.setup();
  mount(<Offer />);
  await user.click(screen.getByRole("button", { name: "check" }));
  await waitFor(() => expect(v2Mock).toHaveBeenCalled());
  await act(async () => {});
  expect(screen.queryByRole("alertdialog") !== null).toBe(offered);
});
