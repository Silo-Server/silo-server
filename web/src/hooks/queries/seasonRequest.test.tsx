import { focusManager, QueryClient, useQuery } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";
import { catalogKeys, requestKeys } from "./keys";
import {
  body,
  click,
  json,
  label,
  mutationsSettled,
  newClient,
  renderSeason,
  season,
  stubServer,
  wrapperFor,
  type StateAnswer,
} from "./seasonRequest.test-support";
import { storedDespiteError, useSaveEpisodeOrder } from "./episodeOrder";
import { useRefusedSeasons, useSeasonRequest } from "./useRequests";

// The renumbering job a saved episode order queues ends only when a test
// settles it.
const job = vi.hoisted(() => ({ settle: (_ok: boolean) => {} }));
vi.mock("@/components/realtimeEventsContext", () => ({
  useRealtimeEventsActions: () => ({
    awaitAdminJob: () =>
      new Promise((resolve, reject) => {
        job.settle = (ok) => (ok ? resolve({}) : reject(new Error("job failed")));
      }),
  }),
}));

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

  it("keeps a refusal in a shared store after the hook that got it unmounts", async () => {
    // A season card in a run that folds unmounts; unfolding mounts a new one.
    const server = stubServer({ "season-2": "requestable" });
    const queryClient = newClient();
    const store = renderHook(() => useRefusedSeasons()).result;
    const mount = () =>
      renderHook(() => useSeasonRequest(season(2), undefined, true, store.current), {
        wrapper: wrapperFor(queryClient),
      });
    const first = mount();
    await waitFor(() => expect(first.result.current.kind).toBe("requestable"));
    click(first.result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    act(() => server.settlePost(422));
    await mutationsSettled(queryClient);
    first.unmount();
    const second = mount();
    await waitFor(() => {
      const read = queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"));
      expect(read?.fetchStatus).toBe("idle");
      expect(read?.status).toBe("success");
    });
    expect(second.result.current.kind).toBe("none");
    queryClient.clear();
  });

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

  // A season keeps its ID when an admin corrects its number, so the refusal
  // of the old number must not hide the corrected request.
  it("offers a refused season again once its request names another season", async () => {
    const server = stubServer({ "season-2": "requestable" });
    server.numbers["season-2"] = 12;
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    click(result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    act(() => server.settlePost(422));
    await mutationsSettled(queryClient);
    expect(result.current.kind).toBe("none");

    server.numbers["season-2"] = 2;
    await act(() =>
      queryClient.resetQueries({ queryKey: requestKeys.seasonStateTitle("series-1") }),
    );
    await waitFor(() => expect(label(result.current)).toBe("request:false"));
    click(result.current);
    await waitFor(() => expect(server.count("POST")).toBe(2));
    expect(JSON.parse(server.calls.filter((c) => c.startsWith("POST"))[1]!.slice(5))).toEqual(
      body(2),
    );
    queryClient.clear();
  });

  // The page labels the chip with the season number it shows, which can lag
  // an admin's renumbering; the request must not name another season.
  it.each([
    { answer: "requestable" as const, matched: "request:false" },
    { answer: "others" as const, matched: "follow:false:false" },
  ])(
    "offers nothing while the shown season number differs from the $answer answer's",
    async ({ answer, matched }) => {
      const server = stubServer({ "season-2": answer });
      server.numbers["season-2"] = 3;
      const queryClient = newClient();
      const shown = (n: number) => ({
        content_id: "season-2",
        series_id: "series-1",
        season_number: n,
      });
      const page = renderHook(
        (props: { n: number }) => useSeasonRequest(shown(props.n), undefined, true),
        {
          wrapper: wrapperFor(queryClient),
          initialProps: { n: 2 },
        },
      );
      await waitFor(() => expect(server.count("GET season-2")).toBe(1));
      await waitFor(() =>
        expect(
          queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"))?.status,
        ).toBe("success"),
      );
      expect(page.result.current.kind).toBe("none");
      page.rerender({ n: 3 });
      expect(label(page.result.current)).toBe(matched);
      queryClient.clear();
    },
  );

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
  it("offers no Request after an episode order is saved until a fresh read answers", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "requestable" };
    const server = serveEpisodeOrder(stubServer(states));
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    const save = renderHook(() => useSaveEpisodeOrder("series-1", "Series"), {
      wrapper: wrapperFor(queryClient),
    });

    // The season is renumbered: the cached request would ask for another season.
    states["season-2"] = "none";
    server.hangNext.add("season-2");
    const reads = server.count("GET season-2");
    act(() => {
      save.result.current.mutate({
        etag: '"order#1"',
        body: { provider: "tvdb", order_id: "absolute", file_order: "", layout: "seasons" },
      });
    });
    await waitFor(() => expect(server.count("GET season-2")).toBe(reads + 1));
    expect(result.current.kind).toBe("none");
    act(() => server.releaseHung());
    await waitFor(() =>
      expect(
        queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"))?.status,
      ).toBe("success"),
    );
    expect(result.current.kind).toBe("none");
    queryClient.clear();
  });

  it("sends one request when two seasons of a title are activated in the same tick", async () => {
    const server = stubServer({ "season-2": "requestable", "season-3": "requestable" });
    const queryClient = newClient();
    const two = renderSeason(queryClient, 2);
    const three = renderSeason(queryClient, 3);
    await waitFor(() => expect(two.result.current.kind).toBe("requestable"));
    await waitFor(() => expect(three.result.current.kind).toBe("requestable"));
    const first = two.result.current;
    const second = three.result.current;
    act(() => {
      if (first.kind === "requestable") first.request();
      if (second.kind === "requestable") second.request();
    });
    await waitFor(() => expect(server.count("POST")).toBe(1));
    act(() => server.settlePost("ok"));
    await mutationsSettled(queryClient);
    expect(server.count("POST")).toBe(1);
    queryClient.clear();
  });

  it.each([
    ["completes", true],
    ["fails", false],
  ])("reads the Request again once the renumbering job %s", async (_name, ok) => {
    const states: Record<string, StateAnswer> = { "season-2": "none" };
    serveEpisodeOrder(stubServer(states));
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() =>
      expect(
        queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"))?.status,
      ).toBe("success"),
    );
    const save = renderHook(() => useSaveEpisodeOrder("series-1", "Series"), {
      wrapper: wrapperFor(queryClient),
    });

    // Mid-job, the read follows the saved order against the old numbering.
    states["season-2"] = "requestable";
    act(() => {
      save.result.current.mutate({
        etag: '"order#1"',
        body: { provider: "tmdb", order_id: "", file_order: "", layout: "seasons" },
      });
    });
    await waitFor(() => expect(result.current.kind).toBe("requestable"));

    // The job renumbered the catalog (or failed): the answer is read again.
    states["season-2"] = "none";
    act(() => job.settle(ok));
    await mutationsSettled(queryClient);
    await waitFor(() => expect(result.current.kind).toBe("none"));
    queryClient.clear();
  });

  it("reloads the series' missing episodes once the renumbering job completes", async () => {
    serveEpisodeOrder(stubServer({}));
    const queryClient = newClient();
    const missing = catalogKeys.itemUnavailableEpisodes("season-2");
    queryClient.setQueryData(missing, { episodes: [] });
    const save = renderHook(() => useSaveEpisodeOrder("series-1", "Series"), {
      wrapper: wrapperFor(queryClient),
    });
    act(() => {
      save.result.current.mutate({
        etag: '"order#1"',
        body: { provider: "tvdb", order_id: "absolute", file_order: "", layout: "seasons" },
      });
    });
    await waitFor(() => expect(queryClient.isMutating()).toBe(1));
    act(() => job.settle(true));
    await mutationsSettled(queryClient);
    expect(queryClient.getQueryState(missing)?.isInvalidated).toBe(true);
    queryClient.clear();
  });

  // The season grid merges its playable and missing episodes by number, so
  // both lists must answer with the renumbered episodes.
  it.each([
    { list: "missing", key: catalogKeys.itemUnavailableEpisodes("season-2") },
    { list: "playable", key: catalogKeys.itemEpisodes("season-2") },
  ])(
    "reads a season's $list episodes again when its first read was still running as the renumbering ended",
    async ({ key }) => {
      serveEpisodeOrder(stubServer({}));
      const queryClient = newClient();
      let releaseFirst: (episodes: string[]) => void = () => {};
      let reads = 0;
      const save = renderHook(() => useSaveEpisodeOrder("series-1", "Series"), {
        wrapper: wrapperFor(queryClient),
      });
      act(() => {
        save.result.current.mutate({
          etag: '"order#1"',
          body: { provider: "tvdb", order_id: "absolute", file_order: "", layout: "seasons" },
        });
      });
      await waitFor(() => expect(queryClient.isMutating()).toBe(1));
      const list = renderHook(
        () =>
          useQuery({
            queryKey: key,
            queryFn: () => {
              reads += 1;
              return reads === 1
                ? new Promise<string[]>((resolve) => (releaseFirst = resolve))
                : Promise.resolve(["renumbered"]);
            },
          }),
        { wrapper: wrapperFor(queryClient) },
      );
      await waitFor(() => expect(reads).toBe(1));
      act(() => job.settle(true));
      await mutationsSettled(queryClient);
      act(() => releaseFirst(["before renumbering"]));
      await waitFor(() => expect(list.result.current.data).toEqual(["renumbered"]));
      queryClient.clear();
    },
  );

  it("offers no Request when a failed save turns out to have been stored", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "requestable" };
    const server = serveEpisodeOrder(stubServer(states));
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(result.current.kind).toBe("requestable"));

    states["season-2"] = "none";
    server.hangNext.add("season-2");
    const reads = server.count("GET season-2");
    const sent = {
      provider: "tvdb",
      order_id: "absolute",
      file_order: "",
      layout: "seasons" as const,
    };
    let stored: string | null = null;
    await act(async () => {
      stored = await storedDespiteError(queryClient, "series-1", '"order#1"', sent);
    });
    expect(stored).toBe('"order#2"');
    await waitFor(() => expect(server.count("GET season-2")).toBe(reads + 1));
    expect(result.current.kind).toBe("none");
    act(() => server.releaseHung());
    await waitFor(() =>
      expect(
        queryClient.getQueryState(requestKeys.seasonState("series-1", "season-2"))?.status,
      ).toBe("success"),
    );
    expect(result.current.kind).toBe("none");
    queryClient.clear();
  });
});

/**
 * Adds the episode order to the stub server: a save queues a job, and a read
 * answers the order last saved.
 */
function serveEpisodeOrder<S>(server: S): S {
  const serve = globalThis.fetch;
  vi.stubGlobal("fetch", async (input: RequestInfo | URL, init?: RequestInit) => {
    const request = input instanceof Request ? input : null;
    const url = String(request ? request.url : input);
    if (!url.includes("/episode-order")) return serve(input, init);
    if ((request?.method ?? init?.method) === "PUT") {
      return json({ id: "job-1", kind: "item_refresh", state: "queued" }, 202);
    }
    const response = json({
      choice: { provider: "tvdb", order_id: "absolute", file_order: "", layout: "seasons" },
      providers: [],
    });
    response.headers.set("ETag", '"order#2"');
    return response;
  });
  return server;
}
