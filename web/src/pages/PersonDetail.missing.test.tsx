// @vitest-environment jsdom
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter, Route, Routes } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import { V2ProblemError } from "@/api/v2/request";
import { requestKeys } from "@/hooks/queries/keys";
import PersonDetail from "./PersonDetail";

vi.mock("@/api/v2/people", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/people")>("@/api/v2/people")),
  getPerson: vi.fn(async () => {
    throw new V2ProblemError("getPerson", {
      type: "https://siloserver.org/docs/api/v2/problems/not_found",
      title: "Not found",
      status: 404,
      detail: "No such person.",
      instance: "/api/v2/catalog/people/7",
    });
  }),
  getPersonMissingTitlesCapability: vi.fn(async () => ({ allowed: true })),
}));
vi.mock("@/hooks/queries/catalog", () => ({
  useCatalogWindow: () => ({ items: [], total: 0, isLoading: false, isError: false }),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => false }));

afterEach(cleanup);

it("restarts the cached missing lists when the person turns out hidden", async () => {
  // A lowered rating limit can hide a person, and it changes what other
  // people's missing lists may show; no event may have said so.
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const other = requestKeys.personMissing("8", undefined);
  client.setQueryData(other, {
    pages: [{ tmdb_linked: true, items: [] }],
    pageParams: [undefined],
  });
  render(
    <MemoryRouter initialEntries={["/person/7"]}>
      <QueryClientProvider client={client}>
        <Routes>
          <Route path="/person/:id" element={<PersonDetail />} />
        </Routes>
      </QueryClientProvider>
    </MemoryRouter>,
  );

  await screen.findByRole("heading");
  await waitFor(() => expect(client.getQueryData(other)).toBeUndefined());
});
