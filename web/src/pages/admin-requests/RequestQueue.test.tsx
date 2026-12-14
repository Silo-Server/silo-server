import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { expect, it, vi } from "vitest";
import { RequestQueue } from "./RequestQueue";

it("moves between delivery views with the keyboard without losing the requester filter", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal("fetch", async (input: RequestInfo | URL) =>
    Response.json(
      String(input instanceof Request ? input.url : input).endsWith("/capabilities")
        ? { fulfillment_views: true }
        : { items: [] },
    ),
  );
  const router = createMemoryRouter([{ path: "/", element: <RequestQueue /> }], {
    initialEntries: ["/?view=needs_approval&user=7"],
  });
  try {
    render(
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
    const available = await screen.findByRole("button", { name: "Available" });
    const all = screen.getByRole("button", { name: "All" });
    available.focus();
    expect(router.state.location.search).toContain("view=needs_approval");
    fireEvent.keyDown(available, { key: "ArrowRight" });
    await waitFor(() => expect(all).toHaveAttribute("aria-pressed", "true"));
    expect(all).toHaveFocus();
    expect(router.state.location.search).toContain("user=7");
    fireEvent.keyDown(all, { key: "ArrowLeft" });
    await waitFor(() => expect(available).toHaveAttribute("aria-pressed", "true"));
    expect(available).toHaveFocus();
    expect(router.state.location.search).toContain("view=available");
  } finally {
    router.dispose();
    client.clear();
    vi.unstubAllGlobals();
  }
});
