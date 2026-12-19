import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import {
  act,
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { toast } from "sonner";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { SectionItem } from "@/api/types";
import { useSubmitTasteSeed } from "@/hooks/queries/tasteSeed";
import TasteSeed from "./TasteSeed";

const onboarding = vi.hoisted(() => ({
  write: vi.fn(),
  capabilityReads: [] as ({ enabled?: boolean } | undefined)[],
}));
// The picker records the favorites onboarding task; the fetch stubs below
// answer only the picker's own requests.
vi.mock("@/hooks/queries/onboarding", () => ({
  useOnboardingCapabilities: (options?: { enabled?: boolean }) => {
    onboarding.capabilityReads.push(options);
    return { data: { compact_flow: true, tasks: true } };
  },
  useWriteOnboardingTask: () => ({ mutate: onboarding.write }),
}));
import { tasteBrowseBatch, tasteRound } from "./tasteSeedRound";

// Rendering several pages of real cards takes a few seconds. The paging
// and save cases exercise the same query cache and router through Back and Done.
function openPicker(client = new QueryClient({ defaultOptions: { queries: { retry: false } } })) {
  setAccessToken("test-session");
  setProfileId("viewer");
  const picker = () => (
    <MemoryRouter initialEntries={["/taste-seed"]}>
      <QueryClientProvider client={client}>
        <Routes>
          <Route path="/taste-seed" element={<TasteSeed />} />
          <Route path="/recommendations" element={<h1>For You</h1>} />
        </Routes>
      </QueryClientProvider>
    </MemoryRouter>
  );
  const view = render(picker());
  return (id: string) => {
    setProfileId(id);
    view.rerender(picker());
  };
}

const items = ["Beacon", "Comet", "Echo", "Quartz"].map((title, index) => ({
  content_id: title,
  title,
  type: "movie",
  user_state: { is_favorite: index < 3 },
}));

function card(id: string, genres: string[], language = "en"): SectionItem {
  return {
    content_id: id,
    title: id,
    genres,
    original_language: language,
    type: "movie",
    year: 2020,
    status: "matched",
    rating_imdb: null,
    overview: "",
    poster_url: "",
    poster_thumbhash: "",
    backdrop_url: "",
    backdrop_thumbhash: "",
    logo_url: "",
  };
}

it("prefers a focused match over a long tag list and breaks up runs of the same genre", () => {
  const picks = [card("pick", ["Adventure", "Drama", "Crime"])];
  const broad = card("broad", [
    "Crime",
    "Drama",
    "Adventure",
    "Comedy",
    "Horror",
    "Fantasy",
    "Music",
    "Thriller",
  ]);
  const close = Array.from({ length: 5 }, (_, i) => card("close" + i, ["Adventure", "Drama"]));
  const pool = [broad, ...close, card("other", ["Comedy"])];
  expect(tasteBrowseBatch(pool, picks, 6)[0]).toBe(close[0]);
  const round = tasteRound(pool, picks);
  expect(round.ids[0]).toBe("close0");
  expect(round.ids.join(" ")).not.toMatch(/close\d close\d close\d/);
});

it("gives quieter interests a turn even when the strongest genre has plenty of matches", () => {
  const picks = ["Drama", "Drama", "Drama", "Comedy", "Mystery", "Adventure"].map((genre, i) =>
    card("pick" + i, [genre]),
  );
  const pool = ["Drama", "Comedy", "Mystery", "Adventure", "Horror", "Music"].flatMap((genre) =>
    Array.from({ length: 10 }, (_, i) => card(genre + i, [genre])),
  );
  const first = tasteRound(pool, picks);
  const second = tasteRound(
    pool.filter((item) => !first.ids.includes(item.content_id)),
    picks,
    [first],
  );
  expect(first.ids[0]).toMatch(/^Drama/);
  expect(second.ids[0]).toMatch(/^Adventure/);
  expect(second.genres[0]).toBe("Adventure");
  for (const round of [first, second]) {
    expect(round.ids.some((id) => id.startsWith("Horror"))).toBe(true);
    expect(round.ids.some((id) => id.startsWith("Music"))).toBe(true);
    for (const genre of round.genres)
      expect(round.ids.some((id) => id.startsWith(genre))).toBe(true);
  }
});

it("keeps anime in discovery until a viewer picks it, including when earlier pages left many candidates", () => {
  const picks = [
    card("film", ["Adventure", "Drama"]),
    card("animation", ["Animation"]),
    card("jp", ["Drama"], "ja"),
  ];
  const anime = Array.from({ length: 65 }, (_, i) =>
    i % 2
      ? card("anime" + i, ["Adventure", "Animation", "Drama"], "ja")
      : card("anime" + i, ["Drama", "Adventure", "Anime"]),
  );
  const others = Array.from({ length: 36 }, (_, i) => card("movie" + i, ["Drama"]));
  const pool = [...anime, ...others];
  const batch = tasteBrowseBatch(pool, picks, 30);
  expect(batch).toHaveLength(30);
  expect(batch[0]).toBe(others[0]);
  expect(batch.filter((item) => anime.includes(item))).toHaveLength(3);
  const round = tasteRound(pool, picks);
  expect(round.ids).toHaveLength(12);
  expect(round.ids.filter((id) => id.startsWith("anime"))).toHaveLength(1);
  for (const pick of anime.slice(0, 2)) {
    expect(
      tasteBrowseBatch(pool, [pick], 30).filter((item) => anime.includes(item)).length,
    ).toBeGreaterThan(3);
    expect(tasteRound(pool, [pick]).ids[0]).toMatch(/^anime/);
  }
  expect(new Set(tasteBrowseBatch(anime, picks, 30)).size).toBe(30);
});

afterEach(() => {
  cleanup();
  setProfileId(null);
  setAccessToken(null);
  vi.unstubAllGlobals();
});

it("lets the viewer retry a failed first page instead of reporting an empty library", async () => {
  vi.stubGlobal(
    "fetch",
    vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(Response.json({ title: "Unavailable" }, { status: 503 }))
      .mockResolvedValueOnce(Response.json({ items })),
  );
  openPicker();
  fireEvent.click(await screen.findByRole("button", { name: "Try again" }));
  await screen.findByRole("button", { name: /Quartz/ });
  expect(screen.getByRole("button", { name: "Done" })).toBeEnabled();
});

it("opens For You after a save even when reloading the picker would stall", async () => {
  let finishRead!: (response: Response) => void;
  const pending = new Promise<Response>((resolve) => {
    finishRead = resolve;
  });
  let saved: unknown;
  let first = true;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") {
      saved = input instanceof Request ? await input.json() : JSON.parse(String(init?.body));
      return Response.json({ added: 1 });
    }
    if (!first) return pending;
    first = false;
    return Response.json({ items });
  });
  openPicker();
  fireEvent.click(await screen.findByRole("button", { name: /Quartz/ }));
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  try {
    expect(await screen.findByRole("heading", { name: "For You" })).toBeTruthy();
    expect(saved).toEqual({ item_ids: ["Quartz"] });
  } finally {
    finishRead(Response.json({ items }));
  }
});

it("rejects a draft if another tab switched the profile just before Done", async () => {
  const error = vi.spyOn(toast, "error");
  const writes: string[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST" || method === "DELETE") {
      writes.push(method);
      return Response.json({ added: 1 });
    }
    return Response.json({ items });
  });
  try {
    openPicker();
    fireEvent.click(await screen.findByText("Quartz"));
    setProfileId("second");
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    await waitFor(() => expect(error.mock.calls.length + writes.length).toBeGreaterThan(0));
    expect(writes).toEqual([]);
    expect(error).toHaveBeenCalled();
  } finally {
    error.mockRestore();
  }
});

function membershipPath(input: RequestInfo | URL) {
  return new URL(input instanceof Request ? input.url : String(input), location.href).pathname;
}

it("retries an unconfirmed pick even after it falls outside the ranked pages", async () => {
  const batches: string[][] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    if ((input instanceof Request ? input.method : init?.method) === "POST") {
      const body = input instanceof Request ? await input.json() : JSON.parse(String(init?.body));
      batches.push(body.item_ids);
      if (batches.length === 1) throw new TypeError("response lost");
      return Response.json({ added: 1 });
    }
    const path = membershipPath(input);
    if (path.endsWith("/personal-lists")) return Response.json({ membership_supported: true });
    if (path.endsWith("/Quartz/membership"))
      return Response.json({ item_id: "Quartz", is_member: false });
    return Response.json({ items: batches.length ? items.slice(0, 3) : items });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  const done = screen.getByRole("button", { name: "Done" });
  fireEvent.click(done);
  const refresh = await screen.findByRole("button", { name: "Refresh" });
  await waitFor(() => expect(refresh).toBeEnabled());
  fireEvent.click(refresh);
  await waitFor(() => expect(done).toBeEnabled());
  fireEvent.click(done);
  await screen.findByRole("heading", { name: "For You" });
  expect(batches).toEqual([["Quartz"], ["Quartz"]]);
});

it("keeps a recovered pick counted when a later ranking moves it off the page", async () => {
  const client = new QueryClient();
  let reordered = false;
  let posts = 0;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    if ((input instanceof Request ? input.method : init?.method) === "POST") {
      posts++;
      throw new TypeError("response lost");
    }
    const path = membershipPath(input);
    if (path.endsWith("/personal-lists")) return Response.json({ membership_supported: true });
    if (path.endsWith("/Quartz/membership")) {
      return Response.json({ item_id: "Quartz", is_member: true });
    }
    const choices = items
      .filter((item) => item.title !== "Echo" && (!reordered || item.title !== "Quartz"))
      .map((item) => ({
        ...item,
        user_state: { is_favorite: item.title !== "Quartz" || posts > 0 },
      }));
    return Response.json({ items: choices });
  });
  openPicker(client);
  fireEvent.click(await screen.findByText("Quartz"));
  const done = screen.getByRole("button", { name: "Done" });
  fireEvent.click(done);
  fireEvent.click(await screen.findByRole("button", { name: "Refresh" }));
  await waitFor(() => expect(done).toBeEnabled());
  reordered = true;
  await act(async () => client.invalidateQueries());
  await waitFor(() => expect(screen.queryByText("Quartz")).toBeNull());
  expect(screen.getByRole("status")).toHaveTextContent("3 selected");
  fireEvent.click(done);
  await screen.findByRole("heading", { name: "For You" });
  expect(posts).toBe(1);
});

it("retries only interrupted additions when reads fail and keeps a short retry unconfirmed", async () => {
  const writes: string[][] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") {
      const body = input instanceof Request ? await input.json() : JSON.parse(String(init?.body));
      writes.push(body.item_ids);
      if (writes.length === 1) throw new TypeError("response lost");
      return Response.json({ added: writes.length === 2 ? 0 : 1 });
    }
    if (method === "DELETE") {
      writes.push(["remove"]);
      return new Response(null, { status: 204 });
    }
    if (membershipPath(input).endsWith("/personal-lists")) throw new TypeError("offline");
    return Response.json({ items });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByText("Beacon"));
  const done = screen.getByRole("button", { name: "Done" });
  fireEvent.click(done);
  fireEvent.click(await screen.findByRole("button", { name: "Refresh" }));
  const retry = await screen.findByRole("button", { name: "Add to Favorites" });
  await waitFor(() => expect(retry).toBeEnabled());
  fireEvent.click(retry);
  await waitFor(() => expect(writes).toHaveLength(2));
  await waitFor(() => expect(retry).toBeEnabled());
  expect(done).toBeDisabled();
  fireEvent.click(retry);
  await waitFor(() => expect(done).toBeEnabled());
  expect(screen.getByRole("button", { name: /^Quartz/ })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Deselect Quartz" })).toBeDisabled();
  expect(screen.getByRole("button", { name: /^Beacon/ })).toBeEnabled();
  fireEvent.click(done);
  await screen.findByRole("heading", { name: "For You" });
  expect(writes).toEqual([["Quartz"], ["Quartz"], ["Quartz"], ["remove"]]);
});

it("sets aside a hidden addition without losing the other edits", async () => {
  const writes: string[][] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    const path = membershipPath(input);
    if (method === "POST") {
      const body = input instanceof Request ? await input.json() : JSON.parse(String(init?.body));
      writes.push(body.item_ids);
      if (writes.length === 1) throw new TypeError("response lost");
      return Response.json({ added: 1 });
    }
    if (method === "DELETE") {
      writes.push(["remove"]);
      return new Response(null, { status: 204 });
    }
    if (path.endsWith("/personal-lists")) return Response.json({ membership_supported: true });
    if (path.endsWith("/Quartz/membership"))
      return Response.json({ type: "not_found", title: "Not found", status: 404 }, { status: 404 });
    if (path.endsWith("/Iris/membership"))
      return Response.json({ item_id: "Iris", is_member: false });
    return Response.json({ items: [...items, { ...items[3], title: "Iris", content_id: "Iris" }] });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByText("Iris"));
  fireEvent.click(screen.getByText("Beacon"));
  const done = screen.getByRole("button", { name: "Done" });
  fireEvent.click(done);
  fireEvent.click(await screen.findByRole("button", { name: "Refresh" }));
  fireEvent.click(await within(screen.getByRole("alert")).findByRole("button", { name: "Skip" }));
  await waitFor(() => expect(done).toBeEnabled());
  expect(screen.getByRole("status")).toHaveTextContent("3 selected");
  fireEvent.click(done);
  await screen.findByRole("heading", { name: "For You" });
  expect(writes).toEqual([["Quartz", "Iris"], ["Iris"], ["remove"]]);
});

it("keeps save counts and locks across an access reset without retaining old cards", async () => {
  const client = new QueryClient();
  let reset = false;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") return Response.json({ added: 1 });
    if (method === "DELETE") throw new TypeError("response lost");
    return Response.json({ items: reset ? items.slice(0, 3) : items });
  });
  openPicker(client);
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByText("Beacon"));
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  await screen.findByRole("alert");
  reset = true;
  await act(async () => client.resetQueries());
  await waitFor(() => expect(screen.queryByText("Quartz")).toBeNull());
  const beacon = await screen.findByRole("button", { name: /^Beacon/, pressed: true });
  expect(beacon).toBeDisabled();
  expect(screen.getByRole("alert")).toHaveTextContent("Added to favorites · 1");
  expect(screen.getByRole("alert")).toHaveTextContent("Status unavailable · 1");
});

it("lets the profile retry just the interrupted removal when membership becomes hidden", async () => {
  const deletes: string[] = [];
  let checks = 0;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = membershipPath(input);
    if ((input instanceof Request ? input.method : init?.method) === "DELETE") {
      deletes.push(path.split("/").at(-1)!);
      if (deletes.length === 1) throw new TypeError("response lost");
      return new Response(null, { status: 204 });
    }
    if (path.endsWith("/personal-lists")) return Response.json({ membership_supported: true });
    if (path.endsWith("/Beacon/membership")) {
      checks++;
      return Response.json({ type: "not_found", title: "Not found", status: 404 }, { status: 404 });
    }
    return Response.json({
      items: [...items, { ...items[0], title: "Iris", content_id: "Iris" }]
        .filter((item) => !deletes.length || item.title !== "Beacon")
        .map((item) => ({ ...item, user_state: { is_favorite: true } })),
    });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Beacon"));
  fireEvent.click(screen.getByText("Echo"));
  const done = screen.getByRole("button", { name: "Done" });
  fireEvent.click(done);
  const refresh = await screen.findByRole("button", { name: "Refresh" });
  fireEvent.click(refresh);
  await waitFor(() => expect(checks).toBe(1));
  await waitFor(() => expect(refresh).toBeEnabled());
  expect(deletes).toEqual(["Beacon"]);
  expect(done).toBeDisabled();
  fireEvent.click(screen.getByRole("button", { name: "Remove from Favorites" }));
  await waitFor(() => expect(done).toBeEnabled());
  expect(deletes).toEqual(["Beacon", "Beacon"]);
  fireEvent.click(done);
  await screen.findByRole("heading", { name: "For You" });
  expect(deletes).toEqual(["Beacon", "Beacon", "Echo"]);
});

it("keeps an interrupted removal locked until membership is known", async () => {
  let deletes = 0;
  let checks = 0;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    if ((input instanceof Request ? input.method : init?.method) === "DELETE") {
      if (++deletes === 1) throw new TypeError("response lost");
      return new Response(null, { status: 204 });
    }
    const path = membershipPath(input);
    if (path.endsWith("/personal-lists")) return Response.json({ membership_supported: true });
    if (path.endsWith("/Beacon/membership")) {
      checks++;
      return Response.json({ item_id: "Beacon", is_member: checks === 1 ? undefined : true });
    }
    return Response.json({
      items: items.map((i) => ({
        ...i,
        user_state: deletes && i.title === "Beacon" ? undefined : { is_favorite: true },
      })),
    });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Beacon"));
  const done = screen.getByRole("button", { name: "Done" });
  fireEvent.click(done);
  const refresh = await screen.findByRole("button", { name: "Refresh" });
  await waitFor(() => expect(refresh).toBeEnabled());
  fireEvent.click(refresh);
  await waitFor(() => expect(checks).toBe(1));
  await waitFor(() => expect(refresh).toBeEnabled());
  expect(done).toBeDisabled();
  fireEvent.click(refresh);
  await waitFor(() => expect(done).toBeEnabled());
  fireEvent.click(done);
  await screen.findByRole("heading", { name: "For You" });
  expect(deletes).toBe(2);
});

it("checks a short addition count before removing favorites and retries only the missing title", async () => {
  const writes: string[][] = [];
  const choices = [...items, { ...items[3], title: "Iris", content_id: "Iris" }];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") {
      const body = input instanceof Request ? await input.json() : JSON.parse(String(init?.body));
      writes.push(body.item_ids);
      return Response.json({ added: 1 });
    }
    if (method === "DELETE") {
      writes.push(["remove"]);
      return new Response(null, { status: 204 });
    }
    const path = membershipPath(input);
    if (path.endsWith("/personal-lists")) return Response.json({ membership_supported: true });
    if (path.endsWith("/membership")) {
      const id = path.split("/").at(-2);
      return Response.json({ item_id: id, is_member: id === "Quartz" });
    }
    return Response.json({ items: choices });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByText("Iris"));
  fireEvent.click(screen.getByText("Beacon"));
  const done = screen.getByRole("button", { name: "Done" });
  fireEvent.click(done);
  const refresh = await screen.findByRole("button", { name: "Refresh" });
  expect(writes).toEqual([["Quartz", "Iris"]]);
  await waitFor(() => expect(refresh).toBeEnabled());
  fireEvent.click(refresh);
  await waitFor(() => expect(done).toBeEnabled());
  fireEvent.click(done);
  await screen.findByRole("heading", { name: "For You" });
  expect(writes).toEqual([["Quartz", "Iris"], ["Iris"], ["remove"]]);
});

it("checks membership after losing the first save response before retrying edits", async () => {
  const writes: string[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST" || method === "DELETE") {
      writes.push(method);
      if (method === "POST") throw new TypeError("response lost");
      return new Response(null, { status: 204 });
    }
    const path = membershipPath(input);
    if (path.endsWith("/personal-lists")) return Response.json({ membership_supported: true });
    if (path.endsWith("/Quartz/membership"))
      return Response.json({ item_id: "Quartz", is_member: true });
    return Response.json({ items });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByText("Beacon"));
  const done = screen.getByRole("button", { name: "Done" });
  fireEvent.click(done);
  const refresh = await screen.findByRole("button", { name: "Refresh" });
  expect(done).toBeDisabled();
  expect(within(screen.getByRole("alert")).getByText("Quartz")).toBeInTheDocument();
  await waitFor(() => expect(refresh).toBeEnabled());
  fireEvent.click(refresh);
  await waitFor(() => expect(done).toBeEnabled());
  fireEvent.click(done);
  await screen.findByRole("heading", { name: "For You" });
  expect(writes).toEqual(["POST", "DELETE"]);
});

it("shows the saved titles and retries only the failed edit even before refreshing", async () => {
  const writes: string[] = [];
  let first = true;
  let finish!: (res: Response) => void;
  const refreshing = new Promise<Response>((resolve) => {
    finish = resolve;
  });
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST" || method === "DELETE") {
      writes.push(method);
      if (method === "POST") return Response.json({ added: 1 });
      return writes.length === 2
        ? Response.json({ type: "unavailable", title: "Unavailable", status: 503 }, { status: 503 })
        : new Response(null, { status: 204 });
    }
    if (!first) return refreshing;
    first = false;
    return Response.json({ items });
  });
  try {
    openPicker();
    fireEvent.click(await screen.findByText("Quartz"));
    fireEvent.click(screen.getByText("Beacon"));
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    const progress = await screen.findByRole("alert");
    expect(within(progress).getByText("Quartz")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    await screen.findByRole("heading", { name: "For You" });
    expect(writes).toEqual(["POST", "DELETE", "DELETE"]);
  } finally {
    finish(Response.json({ items }));
  }
});

it("discards edits when another profile's cards are already cached", async () => {
  const writes: string[] = [];
  let reads = 0;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST" || method === "DELETE") {
      writes.push(method);
      return Response.json({ added: 0 });
    }
    reads++;
    return Response.json({
      items: reads === 1 ? items.map((i) => ({ ...i, user_state: { is_favorite: true } })) : items,
    });
  });
  const switchTo = openPicker();
  await screen.findByRole("button", { name: /^Quartz/, pressed: true });
  switchTo("second");
  const quartz = await screen.findByRole("button", { name: /^Quartz/, pressed: false });
  fireEvent.click(quartz);
  fireEvent.click(quartz);
  switchTo("viewer");
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  await screen.findByRole("heading", { name: "For You" });
  expect(writes).toEqual([]);
});

function stubScrolling() {
  let intersect: () => void;
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      constructor(callback: (entries: { isIntersecting: boolean }[]) => void) {
        intersect = () => callback([{ isIntersecting: true }]);
      }
      observe() {}
      disconnect() {}
    },
  );
  return () => act(() => intersect());
}

it("reads past a mostly anime page when more alternatives are available", async () => {
  const scroll = stubScrolling();
  const pool = Array.from({ length: 120 }, (_, i) => {
    const anime = i >= 30 && i < 70;
    return card((anime ? "Anime " : "Film ") + i, anime ? ["Drama", "Anime"] : ["Drama"]);
  });
  vi.stubGlobal("fetch", async (input: RequestInfo | URL) => {
    const params = new URL(input instanceof Request ? input.url : String(input), location.href)
      .searchParams;
    const start = Number(params.get("cursor"));
    const end = start + Number(params.get("limit"));
    return Response.json({
      items: pool.slice(start, end),
      page: { next_cursor: end < pool.length ? String(end) : undefined },
    });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Film 0"));
  scroll();
  await waitFor(() => expect(screen.getAllByText(/^(Anime|Film) \d+$/)).toHaveLength(60));
  expect(screen.getAllByText(/^Anime \d+$/)).toHaveLength(3);
});

it("uses the latest picks for each scroll and eventually shows every card without moving earlier ones", async () => {
  const scroll = stubScrolling();
  const catalog = Array.from({ length: 120 }, (_, i) => ({
    content_id: String(i),
    title: "Card " + i,
    type: "movie",
    genres: [
      i === 0 || (i >= 60 && i < 90) ? "Adventure" : i === 1 || i >= 90 ? "Comedy" : "Drama",
    ],
  }));
  let release!: () => void;
  const pending = new Promise<void>((resolve) => {
    release = resolve;
  });
  vi.stubGlobal("fetch", async (input: RequestInfo | URL) => {
    const params = new URL(input instanceof Request ? input.url : String(input), location.href)
      .searchParams;
    const start = Number(params.get("cursor"));
    const end = start + Number(params.get("limit"));
    if (start === 30) await pending;
    return Response.json({
      items: catalog.slice(start, end),
      page: { next_cursor: end < catalog.length ? String(end) : undefined },
    });
  });
  openPicker();
  await screen.findByText("Card 0");
  const order = () => screen.getAllByText(/^Card \d+$/).map((el) => el.textContent);
  const first = order();
  fireEvent.click(screen.getByText("Card 1"));
  scroll();
  fireEvent.click(screen.getByText("Card 1"));
  fireEvent.click(screen.getByText("Card 0"));
  release();
  await waitFor(() => expect(order()).toHaveLength(60));
  const second = order();
  expect(second.slice(0, 30)).toEqual(first);
  expect(second[30]).toBe("Card 60");
  expect(second.slice(30)).toContain("Card 30");
  fireEvent.click(screen.getByText("Card 0"));
  fireEvent.click(screen.getByText("Card 1"));
  scroll();
  await waitFor(() => expect(order()).toHaveLength(90));
  expect(order().slice(0, 60)).toEqual(second);
  expect(order()[60]).toBe("Card 90");
  scroll();
  await waitFor(() => expect(new Set(order()).size).toBe(120));
});

it("stops after three rounds even with more pages and keeps unseen favorites out of the save", async () => {
  stubScrolling();
  const fresh = Array.from({ length: 48 }, (_, i) => ({
    content_id: "fresh-" + i,
    title: "Fresh " + i,
    type: "series",
  }));
  const writes: string[] = [];
  let reads = 0;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST" || method === "DELETE") {
      writes.push(method);
      return Response.json({ added: 4 });
    }
    reads++;
    if (reads === 2) return Response.json({ title: "Unavailable" }, { status: 503 });
    return Response.json({
      items:
        reads === 1 ? items : [...fresh, { ...items[0], content_id: "unseen", title: "Unseen" }],
      page: { next_cursor: String(reads) },
    });
  });
  openPicker();
  fireEvent.click(await screen.findByRole("button", { name: "Refine your taste profile" }));
  const retry = await screen.findByRole("button", { name: "Try again" });
  expect(screen.getByRole("button", { name: "Done" })).toBeEnabled();
  fireEvent.click(retry);
  const next = await screen.findByRole("button", { name: "Next" });
  expect(screen.getByRole("status")).toHaveTextContent("3 selected");
  expect(screen.queryByText("Quartz")).toBeNull();
  fireEvent.click(screen.getByText("Fresh 0"));
  for (const i of [1, 2, 3]) fireEvent.click(screen.getByText("Fresh " + i));
  fireEvent.click(next);
  expect(screen.queryByText("Fresh 0")).toBeNull();
  expect(screen.getAllByText(/^Fresh /)).toHaveLength(12);
  fireEvent.click(screen.getByRole("button", { name: "Next" }));
  expect(screen.queryByRole("button", { name: "Next" })).toBeNull();
  expect(screen.getByRole("button", { name: "Done" })).toBeEnabled();
  expect(writes).toEqual([]);
  expect(reads).toBe(3);
  fireEvent.click(screen.getByRole("button", { name: "Back" }));
  fireEvent.click(screen.getByRole("button", { name: "Back" }));
  fireEvent.click(screen.getByRole("button", { name: "Back" }));
  expect(screen.getByRole("status")).toHaveTextContent("7 selected");
  expect(screen.getByRole("button", { name: /^Fresh 0/, pressed: true })).toBeEnabled();
  expect(screen.queryByText("Unseen")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  await screen.findByRole("heading", { name: "For You" });
  expect(writes).toEqual(["POST"]);
});

it("reports saved favorites if a later batch fails and leaves removals for retry", async () => {
  setAccessToken("test-session");
  setProfileId("viewer");
  const client = new QueryClient();
  const { result } = renderHook(useSubmitTasteSeed, {
    wrapper: ({ children }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
  });
  const add = Array.from({ length: 201 }, (_, i) => String(i));
  const batches: string[][] = [];
  const methods: string[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    methods.push(input instanceof Request ? input.method : (init?.method ?? "GET"));
    const body = input instanceof Request ? await input.json() : JSON.parse(String(init?.body));
    batches.push(body.item_ids);
    if (batches.length === 2) return Response.json({ title: "Unavailable" }, { status: 503 });
    return Response.json({ added: body.item_ids.length });
  });
  await expect(result.current.mutateAsync({ add, remove: ["old"] })).rejects.toMatchObject({
    added: 200,
    removed: 0,
  });
  expect(methods).toEqual(["POST", "POST"]);
  expect(batches).toEqual([add.slice(0, 200), add.slice(200)]);
});

it("offers a varied round based on unsaved picks and carries choices through Next and Back", async () => {
  const choices = Array.from({ length: 28 }, (_, i) => ({
    content_id: String(i),
    title: "Title " + i,
    type: "movie",
    genres: [i < 3 || i >= 17 ? "Science Fiction" : "Comedy"],
  }));
  const writes: unknown[] = [];
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    if ((input instanceof Request ? input.method : init?.method) === "POST") {
      writes.push(input instanceof Request ? await input.json() : JSON.parse(String(init?.body)));
      return Response.json({ added: 4 });
    }
    return Response.json({ items: choices });
  });
  openPicker();
  const card = (i: number) =>
    screen.getByRole("button", { name: new RegExp("^Title " + i + "(?![0-9])") });
  await screen.findByText("Title 0");
  fireEvent.click(card(0));
  fireEvent.click(card(1));
  expect(screen.queryByRole("button", { name: "Refine your taste profile" })).toBeNull();
  fireEvent.click(card(2));
  expect(screen.getByRole("button", { name: "Done" })).toBeEnabled();
  fireEvent.click(screen.getByRole("button", { name: "Refine your taste profile" }));

  const next = await screen.findByRole("button", { name: "Next" });
  const round = screen.getAllByRole("button", { pressed: false });
  expect(round[0]).toBe(card(17));
  expect(round).toContain(card(3));
  expect(screen.queryByText("Title 0")).toBeNull();
  fireEvent.click(card(17));
  fireEvent.click(next);
  expect(screen.queryByText("Title 17")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Back" }));
  expect(card(17)).toHaveAttribute("aria-pressed", "true");
  expect(writes).toEqual([]);
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  await screen.findByRole("heading", { name: "For You" });
  expect(writes).toEqual([{ item_ids: ["0", "1", "2", "17"] }]);
});

it("records the favorites task once a pick is added", async () => {
  onboarding.write.mockClear();
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") return Response.json({ added: 1 });
    return Response.json({ items });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  await screen.findByRole("heading", { name: "For You" });
  expect(onboarding.write).toHaveBeenCalledWith({ id: "favorites", state: "answered" });
  // Opened directly, the picker asks for the capabilities itself.
  expect(onboarding.capabilityReads.some((options) => options?.enabled !== false)).toBe(true);
});

it("records the favorites task when an addition landed before a removal failed", async () => {
  onboarding.write.mockClear();
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = input instanceof Request ? input.method : init?.method;
    if (method === "POST") return Response.json({ added: 1 });
    if (method === "DELETE") {
      return Response.json(
        {
          type: "https://siloserver.org/docs/api/v2/problems/internal_error",
          title: "Internal error",
          status: 500,
          detail: "x",
          instance: "urn:silo:request:1",
        },
        { status: 500, headers: { "Content-Type": "application/problem+json" } },
      );
    }
    return Response.json({ items });
  });
  openPicker();
  fireEvent.click(await screen.findByText("Quartz"));
  fireEvent.click(screen.getByText("Beacon"));
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  await waitFor(() =>
    expect(onboarding.write).toHaveBeenCalledWith({ id: "favorites", state: "answered" }),
  );
});
