import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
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

it("keeps a cancelled whole-request confirmation separate from closing one queued copy", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const queued = {
    request_id: "r1",
    status: "queued",
    dispatch: "accepted",
    can_close: true,
    attempt: 3,
    updated_at: "2026-01-01T00:00:00Z",
  };
  const request = {
    id: "r1",
    title: "Example",
    outcome: "active",
    status: "queued",
    media_type: "movie",
    tmdb_id: 7,
    can_close: true,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    targets: [
      { ...queued, id: "11", variant: "French dub" },
      { ...queued, id: "12", variant: "Spanish dub" },
    ],
  };
  const writes: unknown[] = [];
  setAccessToken("test");
  setProfileId("admin");
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input instanceof Request ? input.url : input).split("?")[0]!;
    if (path.endsWith("/capabilities"))
      return Response.json({ fulfillment_views: true, close_queued: true, order_recovery: true });
    if (path.endsWith("/requests/r1/close")) {
      writes.push(input instanceof Request ? await input.json() : JSON.parse(String(init?.body)));
      return Response.json({
        ...request,
        updated_at: "2026-01-02T00:00:00Z",
        targets: request.targets.map((target) =>
          target.id === "12"
            ? { ...target, closed: true, can_close: false, status: "failed", dispatch: "rejected" }
            : target,
        ),
      });
    }
    return Response.json({ items: path.endsWith("/admin/requests") ? [request] : [] });
  });
  const router = createMemoryRouter([{ path: "/", element: <RequestQueue /> }]);
  try {
    render(
      <QueryClientProvider client={client}>
        <RouterProvider router={router} />
      </QueryClientProvider>,
    );
    fireEvent.click(await screen.findByRole("button", { name: "Details: Example" }));
    fireEvent.click(await screen.findByRole("button", { name: "Close request" }));
    fireEvent.click(
      within(screen.getByRole("alertdialog")).getByRole("button", { name: "Cancel" }),
    );
    fireEvent.click(screen.getByRole("button", { name: /Close copy.*Spanish dub/ }));
    // A routine download progress refresh must not dismiss the confirmation.
    request.targets[1]!.updated_at = "2026-01-01T00:00:05Z";
    await act(async () => {
      await client.invalidateQueries();
    });
    const prompt = screen.getByRole("alertdialog");
    expect(prompt).toHaveTextContent("Spanish dub");
    expect(writes).toEqual([]);
    fireEvent.click(within(prompt).getByRole("button", { name: "Close copy" }));
    expect(await screen.findByText("Closed")).toBeInTheDocument();
    expect(writes).toEqual([{ confirm: true, scope: "copy", target_id: "12", attempt: 3 }]);
    expect(screen.queryByText("Needs attention")).not.toBeInTheDocument();
  } finally {
    router.dispose();
    client.clear();
    setProfileId(null);
    setAccessToken(null);
    vi.unstubAllGlobals();
  }
});
