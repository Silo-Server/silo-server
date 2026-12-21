import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import {
  json,
  problem,
  record,
  RequestTestApp,
  requestServer,
  systemStatus,
  titlesRoute,
} from "@/components/requests/requestSystem.test-support";
import { usePluginTitle, type PluginTitleInput } from "./useRequestSystem";

function Card({ title }: { title: PluginTitleInput }) {
  const state = usePluginTitle(title);
  return (
    <p data-testid={title.tmdb_id}>
      {state
        ? `${state.record?.label ?? "none"} ${state.requestable} ${state.builtInOpen}`
        : "unknown"}
    </p>
  );
}

function cards(titles: PluginTitleInput[]) {
  render(
    <RequestTestApp>
      {titles.map((title) => (
        <Card key={title.tmdb_id} title={title} />
      ))}
    </RequestTestApp>,
  );
}

const movie = (tmdb_id: number, rest: Partial<PluginTitleInput> = {}): PluginTitleInput => ({
  media_type: "movie",
  tmdb_id,
  ...rest,
});
const active = { "GET /request-system/status": () => json(systemStatus()) };

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("reads a page of cards a hundred titles per call, leaving out what the server refuses", async () => {
  const server = requestServer({ ...active, "POST /request-system/titles": titlesRoute({}) });
  cards([...Array.from({ length: 130 }, (_, index) => movie(index + 1)), movie(0)]);
  await waitFor(() => expect(screen.getByTestId("130")).toHaveTextContent("none true"));
  const sizes = server
    .sent("POST /request-system/titles")
    .map((body) => (body as { titles: unknown[] }).titles.length);
  expect(sizes).toEqual([100, 30]);
  expect(screen.getByTestId("0")).toHaveTextContent("unknown");
});

it("shows the viewer's own open request first, and tells the built-in system's apart", async () => {
  const other = record({ id: undefined, mine: false, label: "Someone's" });
  requestServer({
    ...active,
    "POST /request-system/titles": titlesRoute({
      1: { records: [other, record({ label: "Mine" })] },
      2: { records: [record({ phase: "removed", label: "Gone" })] },
      3: { records: [] },
      4: { records: [record({ phase: "ended", label: "Declined" })] },
    }),
  });
  cards([
    movie(1, { request: { status: "pending" } }),
    movie(2),
    movie(3, { request: { status: "queued" } }),
    movie(4, { availability: "available" }),
  ]);
  await waitFor(() => expect(screen.getByTestId("1")).toHaveTextContent("Mine true false"));
  expect(screen.getByTestId("2")).toHaveTextContent("Gone true false");
  // The plugin has no open request, so the reported one is the built-in system's.
  expect(screen.getByTestId("3")).toHaveTextContent("none false true");
  // The title is there now; that it was declined once says nothing any more.
  expect(screen.getByTestId("4")).toHaveTextContent("none true false");
});

it("asks nothing about titles while the built-in system runs, or its status is unreadable", async () => {
  for (const status of [
    () => json(systemStatus({ active: false })),
    () => problem("internal_error", 500),
  ]) {
    const server = requestServer({ "GET /request-system/status": status });
    cards([movie(1)]);
    await waitFor(() => expect(server.sent("GET /request-system/status")).toHaveLength(1));
    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(server.sent("POST /request-system/titles")).toEqual([]);
    expect(screen.getByTestId("1")).toHaveTextContent("unknown");
    cleanup();
  }
});
