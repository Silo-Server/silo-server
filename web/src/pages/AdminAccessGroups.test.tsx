import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
// @vitest-environment jsdom

import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { installPolicyStorageMocks, jsonResponse } from "./admin-policy/policyTestUtils";
import { stubRadixDom } from "./adminPage.test-support";
import { GROUP, renderPage } from "./AdminAccessGroups.test-support";

vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({}) }));
const adminUsers = vi.hoisted(() => ({
  update: vi.fn(),
  currentGroups: new Map<number, number | null>(),
  data: [] as Array<{
    id: number;
    username: string;
    email: string;
    role: string;
    access_group_id: number | null;
    requests_allowed?: boolean | null;
  }>,
}));
vi.mock("@/hooks/queries/admin/users", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/admin/users")>()),
  useAdminUsers: () => ({
    data: adminUsers.data,
    isPending: false,
    isError: false,
    isSuccess: true,
    refetch: vi.fn(),
  }),
}));
vi.mock("@/api/v2/adminUsers", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/adminUsers")>()),
  updateAdminUser: (...args: unknown[]) => adminUsers.update(...args),
  getAdminUser: async (id: number) => ({
    user: {
      id,
      access_group_id: adminUsers.currentGroups.has(id)
        ? adminUsers.currentGroups.get(id)
        : adminUsers.data.find((candidate) => candidate.id === id)?.access_group_id,
    },
    etag: `"user-${id}"`,
    profileContext: null,
  }),
}));
const toastSuccess = vi.hoisted(() => vi.fn());
vi.mock("sonner", () => ({ toast: { success: toastSuccess, error: vi.fn() } }));

stubRadixDom();

describe("AdminAccessGroups Live TV", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it.each([
    ["open to everyone", "everyone", [], "Live: all channels"],
    ["given every channel", "restricted", ["collection", "all"], "Live: all channels"],
    [
      "given some",
      "restricted",
      ["source", "source", "source_group", "collection"],
      "Live: 4 permissions",
    ],
    ["given none", "restricted", [], "No Live"],
  ])("says on its card what a group gets of Live TV when %s", async (_, mode, held, said) => {
    installPolicyStorageMocks();
    setAccessToken("account");
    setProfileId("owner");
    setProfileToken(null);
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input) => {
        const url = String(input);
        if (url === "/api/v2/admin/tv/settings")
          return jsonResponse({ enabled: true, access_mode: mode }, 200, '"tv"');
        if (url === "/api/v2/admin/tv/access/groups/1")
          return jsonResponse(
            {
              subject: { kind: "group", group_id: "1", name: GROUP.name },
              mode,
              allowances: held.map((kind) => ({ target: { kind }, channels: 1 })),
            },
            200,
            '"held"',
          );
        if (url === "/api/v2/admin/users/capabilities")
          return jsonResponse({ access_groups: true });
        if (url === "/api/v2/admin/access-groups?limit=200")
          return jsonResponse({ items: [GROUP], page: { has_more: false } });
        throw new Error(url);
      }),
    );
    renderPage();
    expect(await screen.findByText(said)).toBeVisible();
  });
});

/** The 412 a stale write gets; `headers` adds to the problem content type. */
function reloadCurrentState(headers: Record<string, string> = {}) {
  return new Response(
    JSON.stringify({
      type: "https://silo.example/problems/precondition_failed",
      title: "Changed",
      status: 412,
      detail: "Reload current state",
    }),
    { status: 412, headers: { "Content-Type": "application/problem+json", ...headers } },
  );
}

describe("AdminAccessGroups revisions and capability", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setAccessToken("account");
    setProfileId("owner");
    setProfileToken(null);
  });
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("keeps a stale draft and requires explicit canonical reload before resubmission", async () => {
    let reads = 0;
    const tags: (string | null)[] = [];
    const bodies: Record<string, unknown>[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input, init) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (url === "/api/v2/admin/users/capabilities")
          return jsonResponse({ access_groups: true });
        if (url.includes("/admin/access-groups?"))
          return jsonResponse({ items: [GROUP], page: { has_more: false } });
        // The group's Live allowances, a card of their own on the page.
        if (url.startsWith("/api/v2/admin/tv/sources")) return jsonResponse({ items: [] });
        if (url.startsWith("/api/v2/admin/tv/access/groups/"))
          return jsonResponse({
            subject: { kind: "group", group_id: "1", name: GROUP.name },
            mode: "everyone",
            allowances: [],
          });
        if (url === "/api/v2/admin/access-groups/1" && method === "GET") {
          reads++;
          return new Response(
            JSON.stringify({ ...GROUP, name: reads === 1 ? "Canonical" : "Someone else's name" }),
            {
              headers: {
                "Content-Type": "application/json",
                ETag: reads === 1 ? '"old"' : '"fresh"',
              },
            },
          );
        }
        if (method === "PUT") {
          tags.push(new Headers(init?.headers).get("If-Match"));
          bodies.push(JSON.parse(String(init?.body)));
          if (tags.length === 1) return reloadCurrentState({ ETag: '"must-not-adopt"' });
          return new Response(JSON.stringify(GROUP), {
            headers: { "Content-Type": "application/json", ETag: '"saved"' },
          });
        }
        if (url.includes("libraries")) return jsonResponse([]);
        return jsonResponse({}, 404);
      }),
    );
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: /Kids/ }));
    const name = await screen.findByLabelText("Name");
    expect(name).toHaveValue("Canonical");
    fireEvent.change(name, { target: { value: "My draft" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await screen.findByText(/Your draft is preserved/);
    expect(name).toHaveValue("My draft");
    expect(screen.getByRole("button", { name: "Save changes" })).toBeDisabled();
    expect(reads).toBe(1);
    fireEvent.click(screen.getByRole("button", { name: "Reload current group" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Save changes" })).toBeEnabled());
    expect(name).toHaveValue("My draft");
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(tags).toEqual(['"old"', '"fresh"']));
    expect(bodies.map((body) => body.name)).toEqual(["My draft", "My draft"]);
  });

  it("saves whether members may invite Watch Party guests", async () => {
    const bodies: Record<string, unknown>[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input, init) => {
        if (init?.method === "PUT") bodies.push(JSON.parse(String(init.body)));
        const url = String(input);
        if (url === "/api/v2/admin/users/capabilities")
          return jsonResponse({ access_groups: true });
        if (/access-groups\/1$/.test(url)) {
          return new Response(JSON.stringify(GROUP), {
            headers: { "Content-Type": "application/json", ETag: '"tag"' },
          });
        }
        if (url.includes("access-groups")) {
          return jsonResponse({ items: [GROUP], page: { has_more: false } });
        }
        // The group's Live allowances, a card of their own on the page.
        if (url.startsWith("/api/v2/admin/tv/sources")) return jsonResponse({ items: [] });
        if (url.startsWith("/api/v2/admin/tv/access/groups/"))
          return jsonResponse({
            subject: { kind: "group", group_id: "1", name: GROUP.name },
            mode: "everyone",
            allowances: [],
          });
        return jsonResponse(url.includes("libraries") ? [] : {});
      }),
    );
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: /Kids/ }));
    fireEvent.click(await screen.findByRole("switch", { name: /Invite Watch Party guests/ }));
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toMatchObject({ watch_party_guests_allowed: false });
  });

  it("keeps delete confirmation after conflict and reloads before retry", async () => {
    let reads = 0;
    const tags: (string | null)[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>(async (input, init) => {
        const url = String(input);
        const method = init?.method ?? "GET";
        if (url === "/api/v2/admin/users/capabilities")
          return jsonResponse({ access_groups: true });
        if (url.includes("/admin/access-groups?"))
          return jsonResponse({ items: [GROUP], page: { has_more: false } });
        // The group's Live allowances, a card of their own on the page.
        if (url.startsWith("/api/v2/admin/tv/sources")) return jsonResponse({ items: [] });
        if (url.startsWith("/api/v2/admin/tv/access/groups/"))
          return jsonResponse({
            subject: { kind: "group", group_id: "1", name: GROUP.name },
            mode: "everyone",
            allowances: [],
          });
        if (url === "/api/v2/admin/access-groups/1" && method === "GET") {
          reads++;
          return new Response(JSON.stringify({ ...GROUP, is_default: false }), {
            headers: {
              "Content-Type": "application/json",
              ETag: reads === 1 ? '"old"' : '"fresh"',
            },
          });
        }
        if (method === "DELETE") {
          tags.push(new Headers(init?.headers).get("If-Match"));
          if (tags.length === 1) return reloadCurrentState();
          return new Response(null, { status: 204 });
        }
        return jsonResponse([]);
      }),
    );
    const router = renderPage();
    fireEvent.click(await screen.findByRole("button", { name: /Kids/ }));
    fireEvent.click(await screen.findByRole("button", { name: "Delete group" }));
    fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Delete" })).toBeDisabled());
    expect(screen.getByRole("alertdialog")).toBeInTheDocument();
    expect(reads).toBe(1);
    fireEvent.click(screen.getByRole("button", { name: "Reload current group" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Delete" })).toBeEnabled());
    fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(tags).toEqual(['"old"', '"fresh"']);
    // Deleting replaces the group's history entry, so Back can't reopen it.
    await waitFor(() => expect(router.state.location.pathname).toBe("/admin/access-groups"));
    await router.navigate(-1);
    expect(router.state.location.pathname).toBe("/admin/access-groups");
  });
});
