import { act, renderHook, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";
import { requestKeys } from "./keys";
import {
  click,
  label,
  mutationsSettled,
  newClient,
  renderSeason,
  stubServer,
  wrapperFor,
  type StateAnswer,
} from "./seasonRequest.test-support";
import { useSeasonRequest } from "./useRequests";

vi.mock("@/components/realtimeEventsContext", () => ({
  useRealtimeEventsActions: () => ({ awaitAdminJob: vi.fn() }),
}));

describe("useSeasonRequest", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => vi.unstubAllGlobals());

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

  it("stops offering a season whose request the server refused (422)", async () => {
    // The server answers requestable for a season TMDB does not list, then
    // refuses the request for it; offering it again would fail again.
    const server = stubServer({ "season-2": "requestable" });
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(result.current.kind).toBe("requestable"));
    click(result.current);
    await waitFor(() => expect(server.count("POST")).toBe(1));
    act(() => server.settlePost(422));
    await mutationsSettled(queryClient);
    expect(server.count("GET season-2")).toBe(2);
    expect(result.current.kind).toBe("none");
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

  it("does not let a read that started before the post release the hold", async () => {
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
    act(() => server.settlePost("ok"));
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
