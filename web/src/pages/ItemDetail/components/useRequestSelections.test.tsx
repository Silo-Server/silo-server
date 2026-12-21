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

const dubID = "result-00000000000000000000000000000001";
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

it.each(["single", "switch", "removed", "result", "expired result"])(
  "sends only eligible seasons with a scoped offer in one series dialog (%s)",
  async (mode) => {
    const result = mode.endsWith("result");
    let body: unknown;
    let submissions = 0;
    vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = new URL(
        input instanceof Request ? input.url : String(input),
        "http://example.test",
      );
      if (url.pathname.endsWith("/status"))
        return Response.json({
          request_results_supported: result,
          request_versions_supported: !result,
          request_selections_supported: true,
        });
      if (url.pathname.includes("/options/")) {
        const scoped = url.searchParams.has("seasons");
        const secondOnly = url.searchParams.get("seasons") === "2";
        const copy = {
          offer: secondOnly ? "second-only" : "unscoped",
          available_seasons: [2],
          options: [],
          requires_approval: true,
        };
        const offers = result
          ? {
              result_offers: [
                {
                  ...copy,
                  id:
                    mode === "expired result" && scoped
                      ? "result-00000000000000000000000000000002"
                      : dubID,
                  label: "French dub",
                },
              ],
            }
          : {
              versions: [
                ...(mode === "switch" && !secondOnly
                  ? [{ ...copy, version: "standard", available_seasons: [1], offer: "standard" }]
                  : []),
                { ...copy, version: mode === "removed" && scoped ? "standard" : "uhd" },
              ],
            };
        return Response.json({
          upgrade: true,
          automatic_unavailable: true,
          offer: "",
          options: [],
          ...offers,
        });
      }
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
    expect(await screen.findByRole("radio", { name: result ? "French dub" : "4K" })).toBeChecked();
    const submit = await screen.findByRole("button", { name: /Request Season 2/i });
    if (mode === "removed" || mode === "expired result") {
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
        ...(result
          ? { result_intent: { id: dubID, offer: "second-only" } }
          : { intent: { selection: "uhd", offer: "second-only" } }),
      }),
    );
    expect(submissions).toBe(1);
    if (result) expect(body).not.toHaveProperty("intent");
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

it("refreshes an expired provider result alongside a legacy version before requesting it", async () => {
  const writes: unknown[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = new URL(
      input instanceof Request ? input.url : String(input),
      "http://example.test",
    ).pathname;
    if (path.endsWith("/status"))
      return Response.json({ request_selections_supported: true, request_results_supported: true });
    if (path.includes("/options/"))
      return Response.json({
        upgrade: true,
        automatic_unavailable: true,
        offer: "",
        options: [],
        selections: [
          {
            id: "17",
            status: "queued",
            version: "automatic",
            result_labels: ["Original", "Commentary"],
          },
        ],
        versions: [{ version: "uhd", offer: "old-tier", options: [], requires_approval: false }],
        result_offers: [
          {
            id: dubID,
            offer: writes.length ? "renewed" : "first",
            label: "French dub",
            includes: ["Archive copy"],
            requires_approval: !!writes.length,
            options: [
              {
                key: "private-key",
                label: "Source",
                single_profile: true,
                default: "p",
                choices: [{ value: "p", label: "Public collection" }],
              },
            ],
          },
        ],
      });
    writes.push(JSON.parse(String(init?.body)));
    if (writes.length > 1) return Response.json({ id: "18", targets: [] });
    return Response.json(
      {
        type: "https://siloserver.org/problems/validation_failed",
        title: "Expired",
        status: 422,
        detail: "Expired",
        instance: path,
        errors: [{ location: "body.result_intent", code: "expired", detail: "Expired" }],
      },
      { status: 422, headers: { "Content-Type": "application/problem+json" } },
    );
  });
  render(
    <QueryClientProvider client={client}>
      <Title />
    </QueryClientProvider>,
  );
  fireEvent.click(await screen.findByText("Request another version"));
  expect(screen.getByText(/Original/)).toHaveTextContent("Commentary");
  expect(screen.queryByText(dubID)).toBeNull();
  expect(screen.getByRole("radio", { name: "4K" })).toBeEnabled();
  fireEvent.click(screen.getByRole("radio", { name: "French dub" }));
  expect(screen.getByText(/Also included/)).toHaveTextContent("Archive copy");
  expect(screen.getByText("Public collection")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Request" }));
  expect(await screen.findByRole("alert")).toBeVisible();
  const submit = screen.getByRole("button", { name: "Request" });
  expect(submit).toBeDisabled();
  expect(writes).toHaveLength(1);
  await waitFor(() => expect(screen.getByRole("radio", { name: "French dub" })).toBeEnabled());
  fireEvent.click(screen.getByRole("radio", { name: "French dub" }));
  expect(screen.getByText(/needs admin approval/)).toBeVisible();
  fireEvent.click(submit);
  await waitFor(() => expect(writes).toHaveLength(2));
  expect(writes[1]).toMatchObject({
    result_intent: { id: dubID, offer: "renewed" },
    options_offer: "renewed",
    options: { "private-key": "p" },
  });
  expect(writes[1]).not.toHaveProperty("intent");
});
