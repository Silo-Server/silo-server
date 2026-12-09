import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";
import { useSeasonRequest } from "./useRequests";

type StateAnswer = "requestable" | "requested" | "none" | "fail";

const body = (season: number) => ({
  media_type: "series",
  tmdb_id: 1416,
  title: "Series",
  seasons: [season],
});

function json(payload: unknown, status = 200): Response {
  return new Response(JSON.stringify(payload), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

/**
 * A server whose season request states the test sets per season id, with a
 * POST it settles by hand.
 */
function stubServer(states: Record<string, StateAnswer>, capability = "available") {
  const calls: string[] = [];
  let settlePost: (ok: boolean) => void = () => {};
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input, init) => {
      const request = input instanceof Request ? input : null;
      const url = String(request ? request.url : input);
      const method = request?.method ?? init?.method ?? "GET";
      if (url.includes("/capabilities/unavailable-episodes")) {
        return json({ state: capability, allowed: true, revision: "1" });
      }
      const match = url.match(/\/catalog\/items\/([^/]+)\/request-state/);
      if (match) {
        const id = decodeURIComponent(match[1]!);
        calls.push(`GET ${id}`);
        const answer = states[id] ?? "none";
        if (answer === "fail") {
          return json({ type: "about:blank", title: "boom", status: 500 }, 500);
        }
        const season = Number(id.split("-").pop());
        return json({
          state: answer,
          season_number: season,
          ...(answer === "requestable" ? { request: body(season) } : {}),
        });
      }
      if (method === "POST" && url.endsWith("/api/v2/requests")) {
        const sent = request ? await request.text() : String(init?.body ?? "");
        calls.push(`POST ${sent}`);
        return new Promise<Response>((resolve) => {
          settlePost = (ok) =>
            resolve(
              ok
                ? json({ id: "r1", media_type: "series", tmdb_id: 1416, status: "pending" }, 201)
                : json({ type: "about:blank", title: "boom", status: 500 }, 500),
            );
        });
      }
      return json({}, 404);
    }),
  );
  return { calls, settlePost: (ok: boolean) => settlePost(ok) };
}

function wrapperFor(queryClient: QueryClient) {
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
}

const newClient = () =>
  new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });

const season = (n: number) => ({ content_id: `season-${n}`, series_id: "series-1" });

describe("useSeasonRequest", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => vi.unstubAllGlobals());

  it("offers the request the server answers and posts its body unchanged", async () => {
    const server = stubServer({ "season-2": "requestable" });
    const queryClient = newClient();
    const { result } = renderHook(() => useSeasonRequest(season(2), undefined, true), {
      wrapper: wrapperFor(queryClient),
    });
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    act(() => {
      if (result.current.kind === "requestable") result.current.request();
    });
    await waitFor(() => expect(server.calls.some((c) => c.startsWith("POST"))).toBe(true));
    expect(JSON.parse(server.calls.find((c) => c.startsWith("POST"))!.slice(5))).toEqual(body(2));
    queryClient.clear();
  });

  it("does not read the request state when the server lacks the capability or the hook is off", async () => {
    const server = stubServer({ "season-2": "requestable" }, "unsupported");
    const queryClient = newClient();
    const { result } = renderHook(() => useSeasonRequest(season(2), undefined, true), {
      wrapper: wrapperFor(queryClient),
    });
    const off = renderHook(() => useSeasonRequest(season(3), undefined, false), {
      wrapper: wrapperFor(newClient()),
    });
    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(server.calls).toEqual([]);
    expect(result.current.kind).toBe("none");
    expect(off.result.current.kind).toBe("none");
    queryClient.clear();
  });

  it("offers nothing when the request state read fails", async () => {
    const server = stubServer({ "season-2": "fail" });
    const queryClient = newClient();
    const { result } = renderHook(() => useSeasonRequest(season(2), undefined, true), {
      wrapper: wrapperFor(queryClient),
    });
    await waitFor(() => expect(server.calls).toContain("GET season-2"));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(result.current.kind).toBe("none");
    queryClient.clear();
  });

  it("holds every Request chip of the title until the re-read after a request settles", async () => {
    const states: Record<string, StateAnswer> = {
      "season-2": "requestable",
      "season-3": "requestable",
    };
    const server = stubServer(states);
    const queryClient = newClient();
    const wrapper = wrapperFor(queryClient);
    const sent = renderHook(() => useSeasonRequest(season(2), undefined, true), { wrapper });
    const other = renderHook(() => useSeasonRequest(season(3), undefined, true), { wrapper });
    await waitFor(() => expect(other.result.current.kind).toBe("requestable"));
    await waitFor(() => expect(sent.result.current.kind).toBe("requestable"));

    act(() => {
      if (sent.result.current.kind === "requestable") sent.result.current.request();
    });
    // In flight: the clicked chip reads Requesting…, the title's other chips hold.
    await waitFor(() => expect(other.result.current.kind).toBe("none"));
    expect(sent.result.current).toMatchObject({ kind: "requestable", pending: true });

    // The server now has the request; the post settles and both seasons re-read.
    states["season-2"] = "requested";
    states["season-3"] = "none";
    const readsBefore = server.calls.filter((c) => c.startsWith("GET")).length;
    act(() => server.settlePost(true));
    await waitFor(() => expect(sent.result.current.kind).toBe("requested"));
    await waitFor(() =>
      expect(server.calls.filter((c) => c.startsWith("GET")).length).toBeGreaterThanOrEqual(
        readsBefore + 2,
      ),
    );
    await waitFor(() => expect(queryClient.isMutating()).toBe(0));
    expect(other.result.current.kind).toBe("none");
    expect(server.calls.filter((c) => c.startsWith("POST"))).toHaveLength(1);
    queryClient.clear();
  });

  it("offers no Request after a failed request until the re-read answers", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "requestable" };
    const server = stubServer(states);
    const queryClient = newClient();
    // Every state the chip renders, so a brief clickable window cannot slip by.
    const rendered: string[] = [];
    const { result } = renderHook(
      () => {
        const state = useSeasonRequest(season(2), undefined, true);
        rendered.push(state.kind === "requestable" ? `request:${state.pending}` : state.kind);
        return state;
      },
      { wrapper: wrapperFor(queryClient) },
    );
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    act(() => {
      if (result.current.kind === "requestable") result.current.request();
    });
    await waitFor(() => expect(server.calls.some((c) => c.startsWith("POST"))).toBe(true));
    const clicked = rendered.length;

    // The server took the request although the response failed.
    states["season-2"] = "requested";
    act(() => server.settlePost(false));
    await waitFor(() => expect(result.current.kind).toBe("requested"));
    expect(rendered.slice(clicked)).not.toContain("request:false");
    queryClient.clear();
  });

  it("stops offering a season whose request the server refused", async () => {
    // The server answers requestable for a season TMDB does not list, then
    // refuses the request for it; offering it again would fail again.
    const server = stubServer({ "season-2": "requestable" });
    const queryClient = newClient();
    const { result } = renderHook(() => useSeasonRequest(season(2), undefined, true), {
      wrapper: wrapperFor(queryClient),
    });
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    act(() => {
      if (result.current.kind === "requestable") result.current.request();
    });
    await waitFor(() => expect(server.calls.some((c) => c.startsWith("POST"))).toBe(true));
    act(() => server.settlePost(false));
    await waitFor(() => expect(queryClient.isMutating()).toBe(0));
    expect(server.calls.filter((c) => c === "GET season-2").length).toBeGreaterThanOrEqual(2);
    expect(result.current.kind).toBe("none");
    queryClient.clear();
  });

  it("sends one request for a double click", async () => {
    const server = stubServer({ "season-2": "requestable" });
    const queryClient = newClient();
    const { result } = renderHook(() => useSeasonRequest(season(2), undefined, true), {
      wrapper: wrapperFor(queryClient),
    });
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    const current = result.current;
    act(() => {
      if (current.kind === "requestable") {
        current.request();
        current.request();
      }
    });
    await waitFor(() => expect(server.calls.some((c) => c.startsWith("POST"))).toBe(true));
    expect(server.calls.filter((c) => c.startsWith("POST"))).toHaveLength(1);
    queryClient.clear();
  });
});
