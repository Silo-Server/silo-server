import { act, waitFor } from "@testing-library/react";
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
  type StateAnswer,
} from "./seasonRequest.test-support";

describe("useSeasonRequest following", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => vi.unstubAllGlobals());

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

  it("does not let a background read, started before a follow answered, release the chip", async () => {
    const server = stubServer({ "season-2": "others" });
    const queryClient = newClient();
    const { result, rendered } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    server.follows.hang = true;
    click(result.current);
    await waitFor(() => expect(server.count("PUT follow")).toBe(1));
    // The season refreshes in the background before the follow is written.
    server.hangNext.add("season-2");
    act(() => {
      void queryClient.refetchQueries({
        queryKey: requestKeys.seasonState("series-1", "season-2"),
      });
    });
    await waitFor(() => expect(server.count("GET season-2")).toBe(2));
    const answered = rendered.length;
    // The follow is written; the refresh answers after it with what it read before.
    act(() => server.releaseFirstHung());
    await waitFor(() => expect(server.count("GET season-2")).toBe(3));
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    await waitFor(() => expect(label(result.current)).toBe("follow:true:false"));
    expect(rendered.slice(answered)).not.toContain("follow:false:false");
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

  it("forgets a failed follow on every season's chip once a follow from another season succeeds", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "others", "season-3": "others" };
    const server = stubServer(states);
    const queryClient = newClient();
    const second = renderSeason(queryClient, 2);
    const third = renderSeason(queryClient, 3);
    await waitFor(() => expect(label(second.result.current)).toBe("follow:false:false"));
    await waitFor(() => expect(label(third.result.current)).toBe("follow:false:false"));
    // Season 2's follow fails, and so do its reads from then on.
    states["season-2"] = "fail";
    server.follows.fail = 500;
    click(second.result.current);
    await mutationsSettled(queryClient);
    expect(label(second.result.current)).toBe("follow:false:false");
    // A follow from season 3 succeeds: season 2 no longer offers to follow.
    server.follows.fail = 0;
    states["season-3"] = "following";
    click(third.result.current);
    await mutationsSettled(queryClient);
    await waitFor(() => expect(label(third.result.current)).toBe("follow:true:false"));
    expect(label(second.result.current)).not.toBe("follow:false:false");
    queryClient.clear();
  });

  it("does not bring back a season's chip from before a successful follow when a later one fails", async () => {
    const states: Record<string, StateAnswer> = { "season-2": "others", "season-3": "others" };
    const server = stubServer(states);
    const queryClient = newClient();
    const second = renderSeason(queryClient, 2);
    const third = renderSeason(queryClient, 3);
    await waitFor(() => expect(label(second.result.current)).toBe("follow:false:false"));
    await waitFor(() => expect(label(third.result.current)).toBe("follow:false:false"));
    // Following from season 3 succeeds, but season 2's read after it fails.
    states["season-2"] = "fail";
    states["season-3"] = "following";
    click(third.result.current);
    await mutationsSettled(queryClient);
    await waitFor(() => expect(label(third.result.current)).toBe("follow:true:false"));
    expect(label(second.result.current)).toBe("none");
    // Unfollowing from season 3 fails, and so does its read after it. While
    // the unfollow is out, season 2 still offers nothing.
    states["season-3"] = "fail";
    server.follows.fail = 500;
    server.follows.hang = true;
    click(third.result.current);
    await waitFor(() => expect(label(third.result.current)).toBe("follow:true:true"));
    expect(label(second.result.current)).toBe("none");
    server.follows.hang = false;
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    expect(label(third.result.current)).toBe("follow:true:false");
    expect(label(second.result.current)).toBe("none");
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

  it("keeps a follow pending until its own re-read answers when another series' follow succeeds", async () => {
    const server = stubServer({ "season-2": "others", "season-5": "others" });
    const queryClient = newClient();
    const first = renderSeason(queryClient, 2);
    const second = renderSeason(queryClient, 5, "series-5");
    await waitFor(() => expect(label(first.result.current)).toBe("follow:false:false"));
    await waitFor(() => expect(label(second.result.current)).toBe("follow:false:false"));
    // Series 5's follow is out first; series 1's follow answers and its re-read hangs.
    server.follows.hang = true;
    click(second.result.current);
    await waitFor(() => expect(server.count("PUT follow")).toBe(1));
    server.hangNext.add("season-2");
    click(first.result.current);
    await waitFor(() => expect(server.count("GET season-2")).toBe(2));
    server.hangNext.add("season-2");
    // Series 5's follow now answers and reads its own title again.
    act(() => server.releaseFirstHung());
    await waitFor(() => expect(label(second.result.current)).toBe("follow:true:false"));
    expect(label(first.result.current)).toBe("follow:false:true");
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    await waitFor(() => expect(label(first.result.current)).toBe("follow:true:false"));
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

  it("sends one follow when two seasons of a title are toggled in the same tick", async () => {
    const server = stubServer({ "season-2": "others", "season-3": "others" });
    const queryClient = newClient();
    const two = renderSeason(queryClient, 2);
    const three = renderSeason(queryClient, 3);
    await waitFor(() => expect(label(two.result.current)).toBe("follow:false:false"));
    await waitFor(() => expect(label(three.result.current)).toBe("follow:false:false"));
    const first = two.result.current;
    const second = three.result.current;
    act(() => {
      if (first.kind === "followable") first.toggle();
      if (second.kind === "followable") second.toggle();
    });
    await mutationsSettled(queryClient);
    expect(server.count("PUT follow")).toBe(1);
    queryClient.clear();
  });
});
