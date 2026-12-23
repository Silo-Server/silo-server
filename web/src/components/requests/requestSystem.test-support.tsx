/* eslint-disable react-refresh/only-export-components -- test helpers, never hot-reloaded. */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { configure } from "@testing-library/react";
import { vi } from "vitest";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router";
import type {
  RequestSystemActionBody,
  RequestSystemActionResult,
  RequestSystemField,
  RequestSystemRecord,
  RequestSystemStatus,
  RequestSystemTitle,
} from "@/api/requestSystem";

// jsdom has no ResizeObserver, which Radix's switches and checkboxes read.
globalThis.ResizeObserver ??= class {
  observe() {}
  unobserve() {}
  disconnect() {}
};

// Each step here waits for one or two answers in turn, which takes longer than
// the default second when the machine is busy.
configure({ asyncUtilTimeout: 5000 });

// A server whose request plugin the test speaks for, at the fetch boundary.

export function json(payload: unknown, status = 200, headers: Record<string, string> = {}) {
  return new Response(JSON.stringify(payload), {
    status,
    headers: { "Content-Type": "application/json", ...headers },
  });
}

export function problem(type: string, status: number, extra: object = {}, headers = {}) {
  return json(
    { type: `https://silo.example/problems/${type}`, title: type, status, detail: type, ...extra },
    status,
    headers,
  );
}

export function systemStatus(change: Partial<RequestSystemStatus> = {}): RequestSystemStatus {
  return {
    state: "available",
    revision: "1",
    allowed: true,
    active: true,
    name: "Plugin",
    plugin_id: "a.plugin",
    capability_id: "requests",
    vocabulary: 1,
    media_type_names: {},
    media_types: ["movie", "series"],
    ready: true,
    approves: [],
    waiting: 0,
    ...change,
  };
}

export function record(change: Partial<RequestSystemRecord> = {}): RequestSystemRecord {
  return {
    id: "record-1",
    revision: 3,
    media_type: "movie",
    tmdb_id: 550,
    title: "Requested Movie",
    phase: "waiting",
    label: "Label from the plugin",
    mine: true,
    created_at: "2026-12-01T10:00:00Z",
    updated_at: "2026-12-01T10:00:00Z",
    ...change,
  };
}

export function field(change: Partial<RequestSystemField> & { id: string }): RequestSystemField {
  return { type: "text", label: `Field ${change.id}`, required: false, ...change };
}

export function formResult(fields: RequestSystemField[]): RequestSystemActionResult {
  return { result: "form", form: { title: "Plugin form", submit_label: "Send it", fields } };
}

type Answer = Response | Promise<Response>;

/**
 * Answers requests by "METHOD /path" (without /api/v2), newest route first.
 * Anything without a route is a 404, as on a server without the operation.
 */
export function requestServer(routes: Record<string, (body: unknown, url: URL) => Answer>) {
  const calls: { route: string; body: unknown; url: URL }[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async (input, init) => {
      const request = input instanceof Request ? input : null;
      const url = new URL(request?.url ?? String(input), "http://localhost");
      const method = request?.method ?? init?.method ?? "GET";
      const text = request ? await request.clone().text() : String(init?.body ?? "");
      const body: unknown = text ? JSON.parse(text) : undefined;
      const route = `${method} ${url.pathname.replace("/api/v2", "")}`;
      calls.push({ route, body, url });
      const answer = routes[route];
      if (!answer) return problem("not_found", 404);
      const signal = request?.signal ?? init?.signal;
      return Promise.race([
        answer(body, url),
        new Promise<never>((_, reject) => {
          signal?.addEventListener("abort", () => reject(signal.reason as Error));
        }),
      ]);
    }),
  );
  return {
    calls,
    /** The bodies sent to one route, in order. */
    sent: (route: string) => calls.filter((call) => call.route === route).map((call) => call.body),
    actions: () =>
      calls
        .filter((call) => call.route === "POST /request-system/actions")
        .map((call) => call.body as RequestSystemActionBody),
  };
}

/** Answers queryRequestSystemTitles from what the test knows about each title. */
export function titlesRoute(known: Record<number, Partial<RequestSystemTitle>>) {
  return (body: unknown) =>
    json({
      items: (body as { titles: { media_type: string; tmdb_id: number }[] }).titles.map(
        (title) => ({
          ...title,
          requestable: true,
          built_in_open: false,
          records: [],
          ...known[title.tmdb_id],
        }),
      ),
    });
}

export function recordsPage(items: RequestSystemRecord[], nextCursor?: string) {
  return json({
    items,
    page: { has_more: nextCursor !== undefined, next_cursor: nextCursor ?? null },
  });
}

export function RequestTestApp({ children, path = "/" }: { children: ReactNode; path?: string }) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return (
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[path]}>{children}</MemoryRouter>
    </QueryClientProvider>
  );
}
