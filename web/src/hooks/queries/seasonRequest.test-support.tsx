import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { expect, vi } from "vitest";
import { useSeasonRequest, type SeasonRequest } from "./useRequests";

export type StateAnswer =
  | "requestable"
  | "requested"
  | "unowned"
  | "others"
  | "following"
  | "none"
  | "fail";
type PostOutcome = "ok" | 401 | 403 | 408 | 409 | 422 | 429 | 500 | "network";

export const body = (season: number) => ({
  media_type: "series",
  tmdb_id: 1416,
  title: "Series",
  seasons: [season],
});

export function json(payload: unknown, status = 200): Response {
  return new Response(JSON.stringify(payload), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

export const problem = (status: number) =>
  json({ type: "about:blank", title: "refused", status, detail: "refused" }, status);

/**
 * A server whose season request states the test sets per season id, with a
 * POST it settles by hand.
 */
export function stubServer(states: Record<string, StateAnswer>, capability = "available") {
  const calls: string[] = [];
  // Season ids whose next read hangs until released, answering as the
  // server did when the read started.
  const hangNext = new Set<string>();
  const hung: (() => void)[] = [];
  const posts: Array<(outcome: PostOutcome) => void> = [];
  const tmdbIds: Record<string, number> = {};
  const titleId = (id: string) => tmdbIds[id] ?? 1416;
  // The status the next follow or unfollow answers with, when not 2xx; with
  // hang, the next one waits until the hung reads are released.
  const follows = { fail: 0, hang: false };
  // Season numbers an admin edited, by season id; otherwise the id's suffix.
  const numbers: Record<string, number> = {};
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
        const season = numbers[id] ?? Number(id.split("-").pop());
        // "others": someone else's request the viewer does not follow;
        // "following": someone else's request the viewer follows.
        const others = answer === "others" || answer === "following";
        // "unowned": a request with no word on whose it is.
        if (answer === "unowned") {
          return json({ state: "requested", season_number: season, tmdb_id: titleId(id) });
        }
        const reply = () =>
          json({
            state: others ? "requested" : answer,
            season_number: season,
            ...(answer === "requestable"
              ? { request: { ...body(season), tmdb_id: titleId(id) } }
              : {}),
            ...(answer === "requested" || others
              ? {
                  requested_by_viewer: !others,
                  following: answer !== "others",
                  tmdb_id: titleId(id),
                }
              : {}),
          });
        if (hangNext.delete(id)) {
          const answered = reply();
          return new Promise<Response>((resolve) => hung.push(() => resolve(answered)));
        }
        return reply();
      }
      const follow = new URL(url, "http://localhost").pathname.match(
        /\/api\/v2\/requests\/follows\/series\/(\d+)$/,
      );
      if (follow && (method === "PUT" || method === "DELETE")) {
        calls.push(
          `${method} follow ${follow[1]} ${new URL(url, "http://localhost").searchParams.get("catalog_season_id")}`,
        );
        const answer = () => {
          if (follows.fail) return problem(follows.fail);
          for (const [id, answer] of Object.entries(states)) {
            if (titleId(id) !== Number(follow[1])) continue;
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
          posts.push((outcome) => {
            if (outcome === "network") reject(new TypeError("Failed to fetch"));
            else if (outcome === "ok")
              resolve(
                json(
                  {
                    id: "r1",
                    provider: "tmdb",
                    media_type: "series",
                    tmdb_id: JSON.parse(sent).tmdb_id,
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
          });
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
    numbers,
    releaseHung: () => hung.splice(0).forEach((release) => release()),
    releaseFirstHung: () => hung.shift()?.(),
    tmdbIds,
    settlePost: (outcome: PostOutcome) => {
      const settle = posts.shift();
      if (!settle) throw new Error("No pending request");
      settle(outcome);
    },
  };
}

export function wrapperFor(queryClient: QueryClient) {
  return ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
}

export const newClient = () =>
  new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });

export const season = (n: number, series = "series-1") => ({
  content_id: `season-${n}`,
  series_id: series,
});

/** Renders the hook and records every state it renders, as a chip label. */
export function renderSeason(queryClient: QueryClient, n: number, series = "series-1") {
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

export function label(state: SeasonRequest): string {
  if (state.kind === "requestable") return `request:${state.pending}`;
  if (state.kind === "followable") return `follow:${state.following}:${state.pending}`;
  return state.kind;
}

export function click(state: SeasonRequest) {
  act(() => {
    if (state.kind === "requestable") state.request();
    if (state.kind === "followable") state.toggle();
  });
}

export const mutationsSettled = (queryClient: QueryClient) =>
  waitFor(() => expect(queryClient.isMutating()).toBe(0));
