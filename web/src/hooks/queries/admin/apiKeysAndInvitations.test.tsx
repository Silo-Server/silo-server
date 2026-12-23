import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { adminApiKeyScope, captureAdminApiKeyAuthority } from "@/api/v2/adminApiKeys";
import { invitationScope, captureInvitationAuthority } from "@/api/v2/invitations";
import { adminKeys } from "../keys";
import { useDeleteAccessGroup } from "./accessGroups";
import { useAdminCreateApiKey } from "./apiKeys";
import { useCreateInvitation } from "./invitations";
const key = {
  id: "1",
  user_id: "2",
  label: "Tool",
  rate_tier: "standard",
  key_prefix: "sa_12345678",
  scopes: [],
  created_at: "2026-01-01T00:00:00.000Z",
  username: "admin",
};
function json(body: unknown) {
  return new Response(JSON.stringify(body), { headers: { "Content-Type": "application/json" } });
}
function harness() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return {
    client,
    wrapper: ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
  };
}
beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
// API keys and invitations both return a one-time secret on creation.
describe.each([
  {
    name: "API keys",
    useCreate: useAdminCreateApiKey,
    created: { ...key, key: "creation-secret" },
    capture: captureAdminApiKeyAuthority,
    scope: adminApiKeyScope,
    base: adminKeys.apiKeys(),
    body: { label: "Tool" },
  },
  {
    name: "invitations",
    useCreate: useCreateInvitation,
    created: {
      invitation: key,
      claim_url: "https://example.invalid/invite/creation-secret",
      delivery_status: "sent",
    },
    capture: captureInvitationAuthority,
    scope: invitationScope,
    base: adminKeys.invitations(),
    body: { email: "invitee@example.invalid", role: "user", create_profile: true, show_tour: true },
  },
])("$name", ({ useCreate, created, capture, scope, base, body }) => {
  it("does not cache creation secrets and invalidates only captured list scope", async () => {
    const fetch = vi.fn<typeof globalThis.fetch>(async () => json(created));
    vi.stubGlobal("fetch", fetch);
    const { client, wrapper } = harness();
    const context = capture();
    const target = [...base, scope(context)];
    const other = [...base, "another-profile"];
    client.setQueryData(target, { items: [key] });
    client.setQueryData(other, { items: [key] });
    const { result, unmount } = renderHook(() => useCreate(), { wrapper });
    await act(async () => {
      await result.current.mutateAsync({ body: body as never, profileContext: context });
    });
    expect(client.getQueryState(target)?.isInvalidated).toBe(true);
    expect(client.getQueryState(other)?.isInvalidated).toBe(false);
    expect(
      JSON.stringify(
        client
          .getQueryCache()
          .getAll()
          .map((q) => q.state.data),
      ),
    ).not.toContain("creation-secret");
    act(() => result.current.reset());
    unmount();
    await waitFor(() => expect(client.getMutationCache().getAll()).toHaveLength(0));
    client.clear();
  });
});
// The server revokes a deleted group's expired invitations.
it("refetches the captured scope's invitations after an access group is deleted", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => new Response(null, { status: 204 })),
  );
  const { client, wrapper } = harness();
  const profileContext = captureInvitationAuthority();
  const target = [...adminKeys.invitations(), invitationScope(profileContext)];
  const other = [...adminKeys.invitations(), "another-profile"];
  client.setQueryData(target, { items: [key] });
  client.setQueryData(other, { items: [key] });
  const { result } = renderHook(() => useDeleteAccessGroup(), { wrapper });
  await act(async () => {
    await result.current.mutateAsync({ group: { id: 2 }, etag: '"1"', profileContext } as never);
  });
  expect(client.getQueryState(target)?.isInvalidated).toBe(true);
  expect(client.getQueryState(other)?.isInvalidated).toBe(false);
  client.clear();
});
