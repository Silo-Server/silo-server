// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider, type QueryKey } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import { V2ProblemError } from "@/api/v2/request";
import { requestKeys } from "@/hooks/queries/keys";
import PersonDetail from "./PersonDetail";

const on = { state: "available", allowed: true };
const server = vi.hoisted(() => ({
  capability: { state: "available", allowed: true },
  refusal: null as { type: string; status: number } | null,
}));

vi.mock("@/api/v2/people", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/people")>("@/api/v2/people")),
  getPerson: async () => ({ id: "7", name: "Mara Ellingsen", tmdb_id: "970000001", bio: "Actor" }),
  getPersonMissingTitlesCapability: async () => server.capability,
  getPersonMissingTitles: async () => {
    if (!server.refusal) return { linked: true, results: [], next: undefined };
    throw new V2ProblemError("listPersonMissingTitles", {
      type: `https://siloserver.org/docs/api/v2/problems/${server.refusal.type}`,
      title: "Refused",
      status: server.refusal.status,
      detail: "Requests are off.",
      instance: "/api/v2/catalog/people/7/missing-titles",
    });
  },
}));
vi.mock("@/hooks/queries/catalog", () => ({
  useCatalogWindow: () => ({ items: [], total: 0, isLoading: false, isError: false }),
}));
vi.mock("@/components/ItemGrid", () => ({ default: () => <p>library titles</p> }));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => false }));

afterEach(() => {
  cleanup();
  server.capability = on;
  server.refusal = null;
});

const missing = () => screen.queryByRole("button", { name: "Not in library" });

/** The person page with the list open, and a way to read queries again. */
async function openList() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <MemoryRouter initialEntries={["/person/7"]}>
      <QueryClientProvider client={client}>
        <Routes>
          <Route path="/person/:id" element={<PersonDetail />} />
        </Routes>
      </QueryClientProvider>
    </MemoryRouter>,
  );
  const open = async () => {
    fireEvent.click(await screen.findByRole("button", { name: "Not in library" }));
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(screen.queryByText("library titles")).toBeNull();
  };
  await open();
  const reread = (queryKey: QueryKey) => act(() => client.invalidateQueries({ queryKey }));
  return { open, reread };
}

it.each([
  [
    "the server",
    { type: "capability_disabled", status: 409 },
    { state: "disabled", allowed: false },
  ],
  [
    "this viewer",
    { type: "permission_denied", status: 403 },
    { state: "available", allowed: false },
  ],
])(
  "leaves the open list when it is refused because requests are off for %s",
  async (_, refusal, off) => {
    const { open, reread } = await openList();
    // Only the list is read again: the page still believes it is allowed.
    server.refusal = refusal;
    server.capability = off;
    await reread(requestKeys.personMissingAll());
    await screen.findByText("library titles");
    await waitFor(() => expect(missing()).toBeNull());
    expect(screen.queryByRole("alert")).toBeNull();

    server.refusal = null;
    server.capability = on;
    await reread(requestKeys.personMissingCapability());
    await open();
  },
);

it("does not keep asking for a refused list while the capability still allows it", async () => {
  const { reread } = await openList();
  server.refusal = { type: "capability_disabled", status: 409 };
  await reread(requestKeys.personMissingAll());
  await screen.findByText("library titles");
  expect(missing()).not.toBeNull();
});

it("does not reopen the list by itself when requests come back on", async () => {
  const { reread } = await openList();
  server.capability = { state: "disabled", allowed: false };
  await reread(requestKeys.personMissingCapability());
  await waitFor(() => expect(missing()).toBeNull());

  server.capability = on;
  await reread(requestKeys.personMissingCapability());
  await waitFor(() => expect(missing()).not.toBeNull());
  expect(screen.queryByText("library titles")).not.toBeNull();
});
