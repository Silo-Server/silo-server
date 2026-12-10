import { focusManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";
import { catalogKeys, requestKeys } from "./keys";
import { useSeasonRequest, type SeasonRequest } from "./useRequests";

type StateAnswer =
  | "requestable"
  | "requested"
  | "unowned"
  | "others"
  | "following"
  | "none"
  | "fail";
type PostOutcome = "ok" | 401 | 403 | 408 | 409 | 422 | 429 | 500 | "network";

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

const problem = (status: number) =>
  json({ type: "about:blank", title: "refused", status, detail: "refused" }, status);

/**
 * A server whose season request states the test sets per season id, with a
 * POST it settles by hand.
 */
function stubServer(states: Record<string, StateAnswer>, capability = "available") {
  const calls: string[] = [];
  // Season ids whose next read hangs until released, answering as the
  // server did when the read started.
  const hangNext = new Set<string>();
  const hung: (() => void)[] = [];
  let settlePost: (outcome: PostOutcome) => void = () => {};
  // The status the next follow or unfollow answers with, when not 2xx; with
  // hang, the next one waits until the hung reads are released.
  const follows = { fail: 0, hang: false };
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
        if (answer === "fail") return problem(500);
        const season = Number(id.split("-").pop());
        // "others": someone else's request the viewer does not follow;
        // "following": someone else's request the viewer follows.
        const others = answer === "others" || answer === "following";
        // "unowned": a request with no word on whose it is.
        if (answer === "unowned") {
          return json({ state: "requested", season_number: season, tmdb_id: 1416 });
        }
        const reply = () =>
          json({
            state: others ? "requested" : answer,
            season_number: season,
            ...(answer === "requestable" ? { request: body(season) } : {}),
            ...(answer === "requested" || others
              ? { requested_by_viewer: !others, following: answer !== "others", tmdb_id: 1416 }
              : {}),
          });
        if (hangNext.delete(id)) {
          const answered = reply();
          return new Promise<Response>((resolve) => hung.push(() => resolve(answered)));
        }
        return reply();
      }
      const follow = url.match(/\/api\/v2\/requests\/follows\/series\/(\d+)$/);
      if (follow && (method === "PUT" || method === "DELETE")) {
        calls.push(`${method} follow ${follow[1]}`);
        const answer = () => {
          if (follows.fail) return problem(follows.fail);
          for (const [id, answer] of Object.entries(states)) {
            if (answer === "others" && method === "PUT") states[id] = "following";
            if (answer === "following" && method === "DELETE") states[id] = "others";
          }
          return followed();
        };
        if (follows.hang) {
          follows.hang = false;
          return new Promise<Response>((resolve) => hung.push(() => resolve(answer())));
        }
        return answer();
      }
      function followed() {
        return method === "PUT"
          ? json({
              status: "pending",
              requestable: false,
              reason: "already_requested",
              following: true,
              requested_by_viewer: false,
              state: "pending",
            })
          : new Response(null, { status: 204 });
      }
      if (method === "POST" && url.endsWith("/api/v2/requests")) {
        const sent = request ? await request.text() : String(init?.body ?? "");
        calls.push(`POST ${sent}`);
        return new Promise<Response>((resolve, reject) => {
          settlePost = (outcome) => {
            if (outcome === "network") reject(new TypeError("Failed to fetch"));
            else if (outcome === "ok")
              resolve(
                json(
                  {
                    id: "r1",
                    provider: "tmdb",
                    media_type: "series",
                    tmdb_id: 1416,
                    title: "Series",
                    status: "pending",
                    outcome: "active",
                    state: "pending",
                    seasons: [],
                    season_progress: [],
                    source: "direct",
                    requested_by_user_id: "1",
                    requested_by_profile_id: "p-owner",
                    is_anime: false,
                    targets: [],
                    created_at: "2026-01-02T03:04:05.678Z",
                    updated_at: "2026-01-02T03:04:05.678Z",
                  },
                  201,
                ),
              );
            else resolve(problem(outcome));
          };
        });
      }
      return json({}, 404);
    }),
  );
  const count = (prefix: string) =>
    calls.filter((c) => c === prefix || c.startsWith(`${prefix} `)).length;
  return {
    calls,
    count,
    hangNext,
    follows,
    releaseHung: () => hung.splice(0).forEach((release) => release()),
    releaseFirstHung: () => hung.shift()?.(),
    settlePost: (outcome: PostOutcome) => settlePost(outcome),
  };
}

function wrapperFor(queryClient: QueryClient) {
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
}

const newClient = () =>
  new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });

const season = (n: number, series = "series-1") => ({
  content_id: `season-${n}`,
  series_id: series,
});

/** Renders the hook and records every state it renders, as a chip label. */
function renderSeason(queryClient: QueryClient, n: number, series = "series-1") {
  const rendered: string[] = [];
  const hook = renderHook(
    (props: { n: number; series: string }) => {
      const state = useSeasonRequest(season(props.n, props.series), undefined, true);
      rendered.push(label(state));
      return state;
    },
    { wrapper: wrapperFor(queryClient), initialProps: { n, series } },
  );
  return { ...hook, rendered };
}

function label(state: SeasonRequest): string {
  if (state.kind === "requestable") return `request:${state.pending}`;
  if (state.kind === "followable") return `follow:${state.following}:${state.pending}`;
  return state.kind;
}

function click(state: SeasonRequest) {
  act(() => {
    if (state.kind === "requestable") state.request();
    if (state.kind === "followable") state.toggle();
  });
}

const mutationsSettled = (queryClient: QueryClient) =>
  waitFor(() => expect(queryClient.isMutating()).toBe(0));

describe("useSeasonRequest", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => vi.unstubAllGlobals());

  it("offers the request the server answers and posts its body unchanged", async () => {
    const server = stubServer({ "season-2": "requestable" });
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    click(result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    expect(JSON.parse(server.calls.find((c) => c.startsWith("POST"))!.slice(5))).toEqual(body(2));
    queryClient.clear();
  });

  it("offers following someone else's request, and stops following it", async () => {
    const server = stubServer({ "season-2": "others" });
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    click(result.current);
    await waitFor(() => expect(label(result.current)).toBe("follow:true:false"));
    expect(server.count("PUT follow")).toBe(1);
    expect(server.calls).toContain("PUT follow 1416");
    click(result.current);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    expect(server.calls).toContain("DELETE follow 1416");
    await mutationsSettled(queryClient);
    queryClient.clear();
  });

  it("keeps the chip pending while a follow's re-read runs, reading each season once", async () => {
    const server = stubServer({ "season-2": "others" });
    const queryClient = newClient();
    const { result, rendered } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    const reads = server.count("GET season-2");
    const clicked = rendered.length;
    click(result.current);
    await waitFor(() => expect(label(result.current)).toBe("follow:true:false"));
    await mutationsSettled(queryClient);
    expect(rendered.slice(clicked)).not.toContain("none");
    expect(server.count("GET season-2")).toBe(reads + 1);
    queryClient.clear();
  });

  it("does not let a season's first read, started before a follow answered, stand", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "others", "season-3": "others" };
    const server = stubServer(states);
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    // The PUT flips both seasons to "following"; season 3's first read
    // started before it and answers late with "others".
    server.hangNext.add("season-3");
    click(result.current);
    const opened = renderSeason(queryClient, 3);
    await waitFor(() => expect(server.count("GET season-3")).toBe(1));
    await waitFor(() => expect(server.count("PUT follow")).toBe(1));
    await waitFor(() => expect(server.count("GET season-3")).toBe(2));
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    await waitFor(() => expect(label(opened.result.current)).toBe("follow:true:false"));
    queryClient.clear();
  });

  it("reads the season again after a follow fails, and offers what the server says now", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "others" };
    const server = stubServer(states);
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    // The other viewer's request closed since the page read it.
    states["season-2"] = "requestable";
    server.follows.fail = 409;
    click(result.current);
    await waitFor(() => expect(label(result.current)).toBe("request:false"));
    await mutationsSettled(queryClient);
    queryClient.clear();
  });

  it("keeps the previous chip when a follow fails and so does the read after it", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "following" };
    const server = stubServer(states);
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:true:false"));
    // The connection drops: the unfollow and the read after it both fail.
    states["season-2"] = "fail";
    server.follows.fail = 500;
    click(result.current);
    await mutationsSettled(queryClient);
    await waitFor(() => expect(server.count("GET season-2")).toBe(2));
    const read = () => queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"));
    await waitFor(() => expect(read()?.status === "error" && read()?.fetchStatus).toBe("idle"));
    expect(label(result.current)).toBe("follow:true:false");
    queryClient.clear();
  });

  it("holds another season's Request while a follow's re-read is out", async () => {
    const server = stubServer({ "season-2": "others", "season-3": "requestable" });
    const queryClient = newClient();
    const page = renderSeason(queryClient, 3);
    await waitFor(() => expect(page.result.current.kind).toBe("requestable"));
    page.rerender({ n: 2, series: "series-1" });
    await waitFor(() => expect(label(page.result.current)).toBe("follow:false:false"));
    server.hangNext.add("season-2");
    server.hangNext.add("season-3");
    click(page.result.current);
    await waitFor(() => expect(server.count("GET season-2")).toBe(2));
    // Back on season 3 while the follow's re-read is still out.
    page.rerender({ n: 3, series: "series-1" });
    await waitFor(() => expect(server.count("GET season-3")).toBe(2));
    expect(page.result.current.kind).toBe("none");
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    queryClient.clear();
  });

  it("holds the chip again once a later follow succeeds and its re-read fails", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "following" };
    const server = stubServer(states);
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:true:false"));
    states["season-2"] = "fail";
    server.follows.fail = 500;
    click(result.current);
    await mutationsSettled(queryClient);
    expect(label(result.current)).toBe("follow:true:false");
    // The unfollow goes through this time; only the read after it fails.
    server.follows.fail = 0;
    click(result.current);
    await mutationsSettled(queryClient);
    await waitFor(() => expect(server.calls).toContain("DELETE follow 1416"));
    const read = () => queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"));
    await waitFor(() => expect(read()?.status === "error" && read()?.fetchStatus).toBe("idle"));
    expect(result.current.kind).toBe("none");
    queryClient.clear();
  });

  it("keeps no other season's Request offered after a failed follow when its own re-read fails", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "others", "season-3": "requestable" };
    const server = stubServer(states);
    const queryClient = newClient();
    const page = renderSeason(queryClient, 3);
    await waitFor(() => expect(page.result.current.kind).toBe("requestable"));
    page.rerender({ n: 2, series: "series-1" });
    await waitFor(() => expect(label(page.result.current)).toBe("follow:false:false"));
    // The connection drops: the follow fails, and so does every read after it.
    states["season-2"] = "fail";
    states["season-3"] = "fail";
    server.follows.fail = 500;
    click(page.result.current);
    await mutationsSettled(queryClient);
    page.rerender({ n: 3, series: "series-1" });
    const read = () => queryClient.getQueryState(requestKeys.seasonState("series-1", "season-3"));
    await waitFor(() => expect(read()?.status === "error" && read()?.fetchStatus).toBe("idle"));
    expect(page.result.current.kind).toBe("none");
    queryClient.clear();
  });

  it("lets the viewer follow another series while a follow of the first is in flight", async () => {
    const server = stubServer({ "season-2": "others", "season-5": "others" });
    const queryClient = newClient();
    const page = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(page.result.current)).toBe("follow:false:false"));
    server.follows.hang = true;
    click(page.result.current);
    await waitFor(() => expect(server.count("PUT follow")).toBe(1));
    // The page moves on to another series while that follow is in flight.
    page.rerender({ n: 5, series: "series-5" });
    await waitFor(() => expect(label(page.result.current)).toBe("follow:false:false"));
    click(page.result.current);
    await waitFor(() => expect(server.count("PUT follow")).toBe(2));
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    queryClient.clear();
  });

  it("does not let a season's first read, started before a follow failed, stand", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "others", "season-3": "others" };
    const server = stubServer(states);
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    server.follows.hang = true;
    click(result.current);
    await waitFor(() => expect(server.count("PUT follow")).toBe(1));
    server.hangNext.add("season-3");
    const opened = renderSeason(queryClient, 3);
    await waitFor(() => expect(server.count("GET season-3")).toBe(1));
    // The request was withdrawn before the follow reached the server.
    states["season-2"] = "none";
    states["season-3"] = "none";
    server.follows.fail = 409;
    // The follow fails first; season 3's first read answers after it.
    act(() => server.releaseFirstHung());
    await waitFor(() => expect(server.count("GET season-3")).toBe(2));
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    await waitFor(() => expect(opened.result.current.kind).toBe("none"));
    expect(server.count("GET season-3")).toBe(2);
    queryClient.clear();
  });

  it("restarts a season's read that was running when a follow failed", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "others", "season-3": "others" };
    const server = stubServer(states);
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    const other = renderSeason(queryClient, 3);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    await waitFor(() => expect(label(other.result.current)).toBe("follow:false:false"));
    server.follows.hang = true;
    click(result.current);
    await waitFor(() => expect(server.count("PUT follow")).toBe(1));
    // Season 3 reads again while the follow is out, before the request closes.
    server.hangNext.add("season-3");
    act(() => {
      void queryClient.refetchQueries({
        queryKey: requestKeys.seasonState("series-1", "season-3"),
      });
    });
    await waitFor(() => expect(server.count("GET season-3")).toBe(2));
    states["season-2"] = "none";
    states["season-3"] = "none";
    server.follows.fail = 409;
    act(() => server.releaseFirstHung());
    await waitFor(() => expect(server.count("GET season-3")).toBe(3));
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    await waitFor(() => expect(other.result.current.kind).toBe("none"));
    queryClient.clear();
  });

  it("keeps a series' follow pending after following another series and coming back", async () => {
    const server = stubServer({ "season-2": "others", "season-5": "others" });
    const queryClient = newClient();
    const page = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(page.result.current)).toBe("follow:false:false"));
    server.follows.hang = true;
    click(page.result.current);
    await waitFor(() => expect(server.count("PUT follow")).toBe(1));
    page.rerender({ n: 5, series: "series-5" });
    await waitFor(() => expect(label(page.result.current)).toBe("follow:false:false"));
    server.follows.hang = true;
    click(page.result.current);
    await waitFor(() => expect(server.count("PUT follow")).toBe(2));
    // Back on the first series while its follow is still out.
    page.rerender({ n: 2, series: "series-1" });
    await waitFor(() => expect(label(page.result.current)).toBe("follow:false:true"));
    click(page.result.current);
    expect(server.count("PUT follow")).toBe(2);
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    queryClient.clear();
  });

  it("sends one follow for a double click", async () => {
    const server = stubServer({ "season-2": "others" });
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    const state = result.current;
    act(() => {
      if (state.kind !== "followable") return;
      state.toggle();
      state.toggle();
    });
    await waitFor(() => expect(label(result.current)).toBe("follow:true:false"));
    expect(server.count("PUT follow")).toBe(1);
    await mutationsSettled(queryClient);
    queryClient.clear();
  });

  it.each(["requested", "unowned"] as const)(
    "reads Requested for a request that is not known to be someone else's (%s), with nothing to follow",
    async (answer) => {
      stubServer({ "season-2": answer });
      const queryClient = newClient();
      const { result } = renderSeason(queryClient, 2);
      await waitFor(() => expect(result.current.kind).toBe("requested"));
      queryClient.clear();
    },
  );

  it("does not read the request state when the server lacks the capability or the hook is off", async () => {
    const server = stubServer({ "season-2": "requestable" }, "unsupported");
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    const offClient = newClient();
    const off = renderHook(() => useSeasonRequest(season(3), undefined, false), {
      wrapper: wrapperFor(offClient),
    });
    await waitFor(() =>
      expect(queryClient.getQueryState(catalogKeys.unavailableEpisodesCapability())?.status).toBe(
        "success",
      ),
    );
    expect(server.calls).toEqual([]);
    expect(result.current.kind).toBe("none");
    expect(off.result.current.kind).toBe("none");
    expect(
      offClient.getQueryState(catalogKeys.unavailableEpisodesCapability())?.dataUpdatedAt ?? 0,
    ).toBe(0);
    queryClient.clear();
  });

  it("offers nothing when the request state read fails", async () => {
    stubServer({ "season-2": "fail" });
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() =>
      expect(
        queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"))?.status,
      ).toBe("error"),
    );
    expect(result.current.kind).toBe("none");
    queryClient.clear();
  });

  it("reads Requesting… only on the season in flight; the title's other seasons hold", async () => {
    const states: Record<string, StateAnswer> = {
      "season-2": "requestable",
      "season-3": "requestable",
    };
    const server = stubServer(states);
    const queryClient = newClient();
    const sent = renderSeason(queryClient, 2);
    const other = renderSeason(queryClient, 3);
    await waitFor(() => expect(other.result.current.kind).toBe("requestable"));
    await waitFor(() => expect(sent.result.current.kind).toBe("requestable"));

    click(sent.result.current);
    await waitFor(() => expect(other.result.current.kind).toBe("none"));
    expect(label(sent.result.current)).toBe("request:true");
    expect(other.rendered.slice(-3)).not.toContain("request:true");

    // The server now has the request; the post settles and both seasons re-read.
    states["season-2"] = "requested";
    states["season-3"] = "none";
    const reads = server.count("GET season-3");
    act(() => server.settlePost("ok"));
    await mutationsSettled(queryClient);
    expect(queryClient.getMutationCache().getAll()[0]?.state.status).toBe("success");
    expect(sent.result.current.kind).toBe("requested");
    expect(other.result.current.kind).toBe("none");
    expect(server.count("GET season-3")).toBe(reads + 1);
    expect(server.count("POST")).toBe(1);
    queryClient.clear();
  });

  it("offers no Request after a request until the re-read answers, and then follows it", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "requestable" };
    const server = stubServer(states);
    const queryClient = newClient();
    const { result, rendered } = renderSeason(queryClient, 2);
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    click(result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    const clicked = rendered.length;

    // The server took the request although the response failed.
    states["season-2"] = "requested";
    act(() => server.settlePost(500));
    await mutationsSettled(queryClient);
    expect(result.current.kind).toBe("requested");
    expect(rendered.slice(clicked)).not.toContain("request:false");
    queryClient.clear();
  });

  it.each([500, 409, 401, 408, 429, "network"] as const)(
    "offers the season again when the post fails (%s) and the re-read says requestable",
    async (outcome) => {
      const server = stubServer({ "season-2": "requestable" });
      const queryClient = newClient();
      const { result } = renderSeason(queryClient, 2);
      await waitFor(() => expect(result.current.kind).toBe("requestable"));
      click(result.current);
      await waitFor(() => expect(server.count("POST")).toBe(1));
      act(() => server.settlePost(outcome));
      await mutationsSettled(queryClient);
      await waitFor(() => expect(label(result.current)).toBe("request:false"));
      expect(server.count("GET season-2")).toBe(2);
      queryClient.clear();
    },
  );

  it.each([422, 403] as const)(
    "stops offering a season whose request the server refused (%s)",
    async (status) => {
      // The server answers requestable for a season TMDB does not list, then
      // refuses the request for it; offering it again would fail again.
      const server = stubServer({ "season-2": "requestable" });
      const queryClient = newClient();
      const { result } = renderSeason(queryClient, 2);
      await waitFor(() => expect(result.current.kind).toBe("requestable"));
      click(result.current);
      await waitFor(() => expect(server.count("POST")).toBe(1));
      act(() => server.settlePost(status));
      await mutationsSettled(queryClient);
      expect(server.count("GET season-2")).toBe(2);
      expect(result.current.kind).toBe("none");
      queryClient.clear();
    },
  );

  it("offers a season again on return when its re-read answers as before", async () => {
    const server = stubServer({ "season-2": "requestable", "season-3": "requestable" });
    const queryClient = newClient();
    const page = renderSeason(queryClient, 2);
    await waitFor(() => expect(page.result.current.kind).toBe("requestable"));
    page.rerender({ n: 3, series: "series-1" });
    await waitFor(() => expect(page.result.current.kind).toBe("requestable"));
    click(page.result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    act(() => server.settlePost(500));
    await mutationsSettled(queryClient);
    // Season 2 was marked stale by the title's re-read; back on it, its read
    // answers exactly as before.
    page.rerender({ n: 2, series: "series-1" });
    await waitFor(() => expect(label(page.result.current)).toBe("request:false"));
    queryClient.clear();
  });

  it("keeps every refused season unoffered after the page moves between seasons", async () => {
    const server = stubServer({ "season-2": "requestable", "season-3": "requestable" });
    const queryClient = newClient();
    const page = renderSeason(queryClient, 2);
    await waitFor(() => expect(page.result.current.kind).toBe("requestable"));
    click(page.result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    act(() => server.settlePost(422));
    await mutationsSettled(queryClient);
    page.rerender({ n: 3, series: "series-1" });
    await waitFor(() => expect(page.result.current.kind).toBe("requestable"));
    click(page.result.current);
    await waitFor(() => expect(server.count("POST")).toBe(2));
    act(() => server.settlePost(403));
    await mutationsSettled(queryClient);
    page.rerender({ n: 2, series: "series-1" });
    await waitFor(() => expect(server.count("GET season-2")).toBeGreaterThan(2));
    await waitFor(() => {
      const read = queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"));
      expect(read?.fetchStatus).toBe("idle");
      expect(read?.isInvalidated).toBe(false);
    });
    expect(page.result.current.kind).toBe("none");
    queryClient.clear();
  });

  it("lets a later read win over a request that succeeded", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "requestable" };
    const server = stubServer(states);
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    click(result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    states["season-2"] = "requested";
    act(() => server.settlePost("ok"));
    await mutationsSettled(queryClient);
    expect(result.current.kind).toBe("requested");

    // An admin declines the request; the next read offers the season again.
    states["season-2"] = "requestable";
    await act(() =>
      queryClient.refetchQueries({ queryKey: requestKeys.seasonStateTitle("series-1") }),
    );
    await waitFor(() => expect(label(result.current)).toBe("request:false"));
    queryClient.clear();
  });

  it("keeps the title held while its re-read fails, and the next read releases it", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "requestable" };
    const server = stubServer(states);
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    click(result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    states["season-2"] = "fail";
    act(() => server.settlePost("network"));
    await mutationsSettled(queryClient);
    expect(result.current.kind).toBe("none");

    states["season-2"] = "requestable";
    await act(() =>
      queryClient.refetchQueries({ queryKey: requestKeys.seasonStateTitle("series-1") }),
    );
    await waitFor(() => expect(label(result.current)).toBe("request:false"));
    expect(server.count("POST")).toBe(1);
    queryClient.clear();
  });

  it("re-reads the title the request was for, and only its active seasons", async () => {
    const states: Record<string, StateAnswer> = {
      "season-1": "requestable",
      "season-2": "requestable",
      "season-9": "requestable",
    };
    const server = stubServer(states);
    const queryClient = newClient();
    // A season of the title visited earlier: cached, no longer on screen.
    const visited = renderSeason(queryClient, 1);
    await waitFor(() => expect(visited.result.current.kind).toBe("requestable"));
    visited.unmount();

    const page = renderSeason(queryClient, 2);
    await waitFor(() => expect(page.result.current.kind).toBe("requestable"));
    click(page.result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    // The page moves on to another title before the request settles.
    page.rerender({ n: 9, series: "series-9" });
    await waitFor(() => expect(page.result.current.kind).toBe("requestable"));
    const before = { s1: server.count("GET season-1"), s9: server.count("GET season-9") };

    act(() => server.settlePost("ok"));
    await mutationsSettled(queryClient);
    // The inactive season of the requested title is marked stale, not read now.
    expect(server.count("GET season-1")).toBe(before.s1);
    expect(
      queryClient.getQueryState(requestKeys.seasonState("series-1", "season-1"))?.isInvalidated,
    ).toBe(true);
    expect(
      queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"))?.isInvalidated,
    ).toBe(true);
    // A successful request refreshes every request surface, so the other
    // title on screen reads once more (a request can change a quota), and
    // offers its season again once that read answers.
    expect(server.count("GET season-9")).toBe(before.s9 + 1);
    await waitFor(() => expect(label(page.result.current)).toBe("request:false"));
    queryClient.clear();
  });

  it.each(["ok", 500] as const)(
    "does not let a read that started before the post (%s) release the hold",
    async (outcome) => {
      const states: Record<string, StateAnswer> = {
        "season-1": "requestable",
        "season-2": "requestable",
      };
      const server = stubServer(states);
      const queryClient = newClient();
      const sent = renderSeason(queryClient, 1);
      const other = renderSeason(queryClient, 2);
      await waitFor(() => expect(other.result.current.kind).toBe("requestable"));
      await waitFor(() => expect(sent.result.current.kind).toBe("requestable"));
      click(sent.result.current);
      await waitFor(() => expect(server.count("POST")).toBe(1));
      const clicked = other.rendered.length;

      // Season 2 starts a read while the post is in flight; it answers late,
      // with what the server said before the request.
      server.hangNext.add("season-2");
      act(() => {
        void queryClient.refetchQueries({
          queryKey: requestKeys.seasonState("series-1", "season-2"),
        });
      });
      await waitFor(() => expect(server.count("GET season-2")).toBe(2));
      states["season-1"] = "requested";
      states["season-2"] = "none";
      act(() => server.settlePost(outcome));
      await waitFor(() => expect(server.count("GET season-2")).toBe(3));
      act(() => server.releaseHung());
      await mutationsSettled(queryClient);
      await waitFor(() =>
        expect(
          queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"))?.fetchStatus,
        ).toBe("idle"),
      );
      expect(other.rendered.slice(clicked)).not.toContain("request:false");
      expect(other.result.current.kind).toBe("none");
      queryClient.clear();
    },
  );

  it("does not let a season's first read, started before the post answered, release the hold", async () => {
    const states: Record<string, StateAnswer> = {
      "season-1": "requestable",
      "season-3": "requestable",
    };
    const server = stubServer(states);
    const queryClient = newClient();
    const sent = renderSeason(queryClient, 1);
    await waitFor(() => expect(sent.result.current.kind).toBe("requestable"));
    click(sent.result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));

    // Season 3 is opened for the first time while the post is in flight; its
    // first read answers late, with what the server said before the request.
    server.hangNext.add("season-3");
    const opened = renderSeason(queryClient, 3);
    await waitFor(() => expect(server.count("GET season-3")).toBe(1));
    states["season-1"] = "requested";
    states["season-3"] = "none";
    act(() => server.settlePost("ok"));
    await waitFor(() => expect(server.count("GET season-3")).toBe(2));
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    expect(opened.rendered).not.toContain("request:false");
    expect(opened.result.current.kind).toBe("none");
    queryClient.clear();
  });

  it("reads a failed request state again when the window regains focus, and only then", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "fail", "season-3": "requestable" };
    const server = stubServer(states);
    // The app turns focus refetching off by default.
    const queryClient = new QueryClient({
      defaultOptions: {
        queries: { retry: false, refetchOnWindowFocus: false },
        mutations: { retry: false },
      },
    });
    const failedRead = renderSeason(queryClient, 2);
    const fine = renderSeason(queryClient, 3);
    await waitFor(() => expect(fine.result.current.kind).toBe("requestable"));
    await waitFor(() =>
      expect(
        queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"))?.status,
      ).toBe("error"),
    );
    expect(failedRead.result.current.kind).toBe("none");

    states["season-2"] = "requestable";
    act(() => {
      focusManager.setFocused(false);
      focusManager.setFocused(true);
    });
    await waitFor(() => expect(label(failedRead.result.current)).toBe("request:false"));
    expect(server.count("GET season-2")).toBe(2);
    expect(server.count("GET season-3")).toBe(1);
    focusManager.setFocused(undefined);
    queryClient.clear();
  });

  it("lets the viewer request another series' season while a request for the first is in flight", async () => {
    const server = stubServer({ "season-2": "requestable", "season-5": "requestable" });
    const queryClient = newClient();
    const page = renderSeason(queryClient, 2);
    await waitFor(() => expect(page.result.current.kind).toBe("requestable"));
    click(page.result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    page.rerender({ n: 5, series: "series-5" });
    await waitFor(() => expect(label(page.result.current)).toBe("request:false"));
    click(page.result.current);
    await waitFor(() => expect(server.count("POST")).toBe(2));
    act(() => server.settlePost("ok"));
    queryClient.clear();
  });

  it("sends one request for a double click", async () => {
    const server = stubServer({ "season-2": "requestable" });
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    const current = result.current;
    act(() => {
      if (current.kind === "requestable") {
        current.request();
        current.request();
      }
    });
    await waitFor(() => expect(server.count("POST")).toBe(1));
    act(() => server.settlePost("ok"));
    await mutationsSettled(queryClient);
    expect(server.count("POST")).toBe(1);
    queryClient.clear();
  });
});
