import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useRequestSelections } from "./useRequestSelections";

function Title({ series = false }) {
  const { action, dialogs } = useRequestSelections({
    media_type: series ? "series" : "movie",
    tmdb_id: 42,
    title: "Example",
  });
  return (
    <>
      {action && <button onClick={action.onClick}>{action.label}</button>}
      {dialogs}
    </>
  );
}

const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
afterEach(() => {
  vi.unstubAllGlobals();
  client.clear();
});

it("follows only the other selection and requires an explicit version before creating a sibling", async () => {
  const writes: string[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = new URL(
      input instanceof Request ? input.url : String(input),
      "http://example.test",
    ).pathname;
    if (path.endsWith("/status"))
      return Response.json({
        request_versions_supported: true,
        request_selections_supported: true,
      });
    if (path.includes("/options/"))
      return Response.json({
        upgrade: true,
        automatic_unavailable: true,
        offer: "",
        options: [],
        selections: [
          {
            id: "17",
            requested_by_viewer: false,
            version: "standard",
            status: "queued",
            can_cancel: false,
            following: false,
          },
        ],
        versions: [{ version: "uhd", offer: "exact", options: [], requires_approval: true }],
      });
    writes.push((init?.method ?? "") + " " + path);
    if (path.endsWith("/follow")) return new Response(null, { status: 204 });
    expect(JSON.parse(String(init?.body)).intent).toEqual({
      version: 1,
      selection: "uhd",
      offer: "exact",
    });
    return Response.json({ id: "18", targets: [] });
  });
  render(
    <QueryClientProvider client={client}>
      <Title />
    </QueryClientProvider>,
  );
  fireEvent.click(await screen.findByText("Request another version"));
  expect(screen.queryByText("Cancel request")).toBeNull();
  expect(writes).toEqual([]);
  fireEvent.click(screen.getByRole("button", { name: /notify/i }));
  await waitFor(() => expect(writes).toEqual(["PUT /api/v2/requests/selections/17/follow"]));
  await waitFor(() => expect(screen.getByRole("radio")).toBeEnabled());
  fireEvent.click(screen.getByRole("radio"));
  const submit = screen.getByText("Request 4K");
  fireEvent.click(submit);
  fireEvent.click(submit);
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(writes).toEqual(["PUT /api/v2/requests/selections/17/follow", "POST /api/v2/requests"]);
});

it.each(["single", "switch", "removed"])(
  "sends only eligible seasons with a scoped offer in one series dialog (%s)",
  async (mode) => {
    let body: unknown;
    let submissions = 0;
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(
        input instanceof Request ? input.url : String(input),
        "http://example.test",
      );
      if (url.pathname.endsWith("/status"))
        return Response.json({
          request_versions_supported: true,
          request_selections_supported: true,
        });
      if (url.pathname.includes("/options/"))
        return Response.json({
          upgrade: true,
          automatic_unavailable: true,
          offer: "",
          options: [],
          versions: [
            ...(mode === "switch" && url.searchParams.get("seasons") !== "2"
              ? [
                  {
                    version: "standard",
                    available_seasons: [1],
                    offer: "standard",
                    options: [],
                    requires_approval: false,
                  },
                ]
              : []),
            {
              version: mode === "removed" && url.searchParams.has("seasons") ? "standard" : "uhd",
              offer: url.searchParams.get("seasons") === "2" ? "second-only" : "unscoped",
              available_seasons: [2],
              options: [],
              requires_approval: true,
            },
          ],
        });
      if (init?.method === "POST") {
        submissions++;
        body = JSON.parse(String(init.body));
        return Response.json({ id: "18", targets: [] });
      }
      return Response.json({
        media_type: "series",
        tmdb_id: 42,
        title: "Example",
        availability: "available",
        recommendations: [],
        request: { requestable: false, reason: "already_available" },
        seasons: [1, 2].map((season_number) => ({
          season_number,
          episode_count: 3,
          air_date: "2020-01-01",
          availability: "available",
          requested: false,
        })),
      });
    });
    render(
      <QueryClientProvider client={client}>
        <Title series />
      </QueryClientProvider>,
    );
    fireEvent.click(await screen.findByText("Request another version"));
    if (mode === "switch") {
      const dialog = screen.getByRole("dialog");
      fireEvent.click(screen.getByRole("radio", { name: "Standard" }));
      expect(await screen.findByRole("switch", { name: "Season 1" })).toBeChecked();
      expect(screen.queryByRole("switch", { name: "Season 2" })).toBeNull();
      fireEvent.click(screen.getByRole("radio", { name: "4K" }));
      expect(screen.getByRole("dialog")).toBe(dialog);
    }
    expect(await screen.findByRole("switch", { name: "Season 2" })).toBeChecked();
    expect(screen.queryByRole("switch", { name: "Season 1" })).toBeNull();
    expect(await screen.findByRole("radio", { name: "4K" })).toBeChecked();
    const submit = await screen.findByRole("button", { name: /Request Season 2/i });
    if (mode === "removed") {
      expect(await screen.findByRole("alert")).toBeVisible();
      expect(submit).toBeDisabled();
      expect(submissions).toBe(0);
      return;
    }
    await waitFor(() => expect(submit).toBeEnabled());
    expect(body).toBeUndefined();
    fireEvent.click(submit);
    fireEvent.click(submit);
    await waitFor(() =>
      expect(body).toMatchObject({
        seasons: [2],
        intent: { selection: "uhd", offer: "second-only" },
      }),
    );
    expect(submissions).toBe(1);
  },
);

it("allows a profile with no version grants to cancel only their own selection", async () => {
  const writes: string[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = new URL(
      input instanceof Request ? input.url : String(input),
      "http://example.test",
    ).pathname;
    if (path.endsWith("/status")) return Response.json({ request_selections_supported: true });
    if (path.includes("/options/"))
      return Response.json({
        upgrade: true,
        automatic_unavailable: true,
        offer: "",
        options: [],
        selections: [
          {
            id: "17",
            requested_by_viewer: false,
            version: "standard",
            status: "queued",
            can_cancel: false,
            following: false,
          },
          {
            id: "18",
            requested_by_viewer: true,
            version: "uhd",
            status: "pending",
            can_cancel: true,
            following: true,
          },
        ],
      });
    writes.push((init?.method ?? "") + " " + path);
    return Response.json({ id: "18", targets: [] });
  });
  render(
    <QueryClientProvider client={client}>
      <Title />
    </QueryClientProvider>,
  );
  fireEvent.click(await screen.findByText("View requests"));
  fireEvent.click(screen.getByRole("button", { name: /cancel request/i }));
  expect(screen.getByRole("alertdialog")).toHaveTextContent("Example · 4K");
  fireEvent.click(screen.getByRole("button", { name: /cancel request/i }));
  await waitFor(() => expect(writes).toEqual(["POST /api/v2/requests/selections/18/cancel"]));
});

it("refreshes the selections when someone else takes the last available version", async () => {
  let reserved = false;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = new URL(
      input instanceof Request ? input.url : String(input),
      "http://example.test",
    ).pathname;
    if (path.endsWith("/status"))
      return Response.json({
        request_versions_supported: true,
        request_selections_supported: true,
      });
    if (path.includes("/options/"))
      return Response.json({
        upgrade: true,
        automatic_unavailable: true,
        offer: "",
        options: [],
        versions: reserved
          ? []
          : [{ version: "uhd", offer: "exact", options: [], requires_approval: true }],
        selections: reserved
          ? [
              {
                id: "18",
                requested_by_viewer: false,
                version: "uhd",
                status: "pending",
                can_cancel: false,
                following: false,
              },
            ]
          : [],
      });
    if (init?.method === "POST") reserved = true;
    return Response.json(
      {
        type: "https://siloserver.org/problems/conflict",
        title: "Conflict",
        status: 409,
        detail: "Already requested",
        instance: path,
      },
      { status: 409, headers: { "Content-Type": "application/problem+json" } },
    );
  });
  render(
    <QueryClientProvider client={client}>
      <Title />
    </QueryClientProvider>,
  );
  fireEvent.click(await screen.findByText("Request another version"));
  fireEvent.click(screen.getByRole("radio"));
  fireEvent.click(screen.getByText("Request 4K"));
  expect(await screen.findByRole("button", { name: /notify/i })).toBeEnabled();
  expect(screen.queryByRole("radio")).toBeNull();
});
