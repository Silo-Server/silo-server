// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { patchChannel } from "@/hooks/queries/tvPatch";
import { channelOf, lineupOf, listServer, type ListServer } from "@/lib/tv/listServer.test-support";
import { useChannelLineup, useFirstChannel } from "./useChannelLineup";

const api = vi.hoisted(() => ({ server: null as unknown }));
const server = () => api.server as ListServer;
vi.mock("@/api/v2/tv", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/tv")>()),
  readTVChannels: (query: never, signal?: AbortSignal) => server().channelList(query, signal),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));

function open(channelId: string) {
  const queryClient = new QueryClient();
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  const hook = renderHook((props: { id: string }) => useChannelLineup(props.id), {
    wrapper,
    initialProps: { id: channelId },
  });
  return { ...hook, queryClient, go: (id: string) => hook.rerender({ id }) };
}
const asked = () => server().channelQueries;

beforeEach(() => {
  api.server = listServer(lineupOf(200_000));
});

describe("the lineup around the playing channel", () => {
  it("knows the channel and its neighbours from one small request, in a lineup of 200,000", async () => {
    const { result } = open("ch-150000");
    await waitFor(() => expect(result.current.listed).toBe(true));
    expect(asked()).toEqual([{ around: "ch-150000", limit: 11 }]);
    expect(result.current.channel?.name).toBe("Channel 150000");
    expect(result.current.upId).toBe("ch-150001");
    expect(result.current.downId).toBe("ch-149999");
    expect(result.current.hasLineup).toBe(true);
  });

  it("steps along the channels it holds without a request, and reads on before they run out", async () => {
    const { result, go } = open("ch-1000");
    await waitFor(() => expect(result.current.listed).toBe(true));
    // Three presses of channel up: each neighbour is known at once, in the same render.
    for (const id of ["ch-1001", "ch-1002", "ch-1003"]) {
      go(id);
      expect(result.current.listed).toBe(true);
      expect(result.current.upId).toBe(`ch-${Number(id.slice(3)) + 1}`);
      expect(result.current.downId).toBe(`ch-${Number(id.slice(3)) - 1}`);
    }
    expect(asked()).toHaveLength(1);
    // The fourth is next to the end of what is held: still known at once, and the channels around it are read.
    go("ch-1004");
    expect(result.current.upId).toBe("ch-1005");
    await waitFor(() => expect(asked()).toHaveLength(2));
    expect(asked()[1]).toEqual({ around: "ch-1004", limit: 11 });
    await waitFor(() => expect(result.current.reading).toBe(false));
    // Five more presses on, one more read: a request every few presses, never one a press.
    for (const id of ["ch-1005", "ch-1006", "ch-1007"]) go(id);
    expect(asked()).toHaveLength(2);
  });

  it("goes round at the ends of the lineup, reading the other end as one channel", async () => {
    const top = open("ch-1");
    await waitFor(() => expect(top.result.current.downId).toBe("ch-200000"));
    expect(top.result.current.upId).toBe("ch-2");
    expect(asked()).toEqual([
      { around: "ch-1", limit: 11 },
      // The last channel by its place, which the count of the lineup gives.
      { limit: 1, offset: 199_999 },
    ]);

    server().channelQueries = [];
    const end = open("ch-200000");
    await waitFor(() => expect(end.result.current.upId).toBe("ch-1"));
    expect(end.result.current.downId).toBe("ch-199999");
    expect(asked()).toEqual([{ around: "ch-200000", limit: 11 }, { limit: 1 }]);
  });

  it("needs no other read for a lineup it holds whole, and offers nowhere to go from the only channel", async () => {
    api.server = listServer(lineupOf(3));
    const { result, go } = open("ch-3");
    await waitFor(() => expect(result.current.upId).toBe("ch-1"));
    expect(result.current.downId).toBe("ch-2");
    go("ch-1");
    expect(result.current.downId).toBe("ch-3");
    expect(asked()).toHaveLength(1);

    api.server = listServer(lineupOf(1));
    const alone = open("ch-1");
    await waitFor(() => expect(alone.result.current.listed).toBe(true));
    expect(alone.result.current.upId).toBeUndefined();
    expect(alone.result.current.downId).toBeUndefined();
  });

  it("says a channel the lists do not hold is not listed, and sends both keys to the first channel", async () => {
    const { result } = open("hidden");
    await waitFor(() => expect(result.current.listed).toBe(false));
    expect(result.current.channel).toBeUndefined();
    expect(result.current.isError).toBe(false);
    await waitFor(() => expect(result.current.firstId).toBe("ch-1"));
    expect(result.current.upId).toBe("ch-1");
    expect(result.current.downId).toBe("ch-1");
    expect(result.current.hasLineup).toBe(true);
    expect(asked()).toEqual([{ around: "hidden", limit: 11 }, { limit: 1 }]);
  });

  it("reads around a channel gone to from elsewhere, and keeps the last neighbours meanwhile", async () => {
    const { result, go } = open("ch-1000");
    await waitFor(() => expect(result.current.listed).toBe(true));
    // Picked in the channel list, far from here.
    go("ch-90000");
    expect(result.current.listed).toBeUndefined();
    // Where it is is not known yet: the keys go nowhere, not to a channel of the stretch left behind.
    expect(result.current.upId).toBeUndefined();
    expect(result.current.downId).toBeUndefined();
    await waitFor(() => expect(result.current.listed).toBe(true));
    expect(result.current.upId).toBe("ch-90001");
    expect(asked()).toHaveLength(2);
  });

  it("shows a favorite turned on at once in the channels it holds", async () => {
    const { result, queryClient } = open("ch-500");
    await waitFor(() => expect(result.current.channel?.favorite).toBe(false));
    patchChannel(queryClient, "profile-1", "ch-500", { favorite: true });
    await waitFor(() => expect(result.current.channel?.favorite).toBe(true));
    expect(asked()).toHaveLength(1);
  });

  it("says the lists could not be read, which is not the same as not listed", async () => {
    server().channelList = async () => {
      throw new Error("offline");
    };
    const { result } = open("ch-5");
    await waitFor(() => expect(result.current.isError).toBe(true), { timeout: 5000 });
    expect(result.current.listed).toBeUndefined();
  });

  it("reads the lineup's first channel alone", async () => {
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>
    );
    const { result } = renderHook(() => useFirstChannel(), { wrapper });
    await waitFor(() => expect(result.current.data?.id).toBe("ch-1"));
    expect(asked()).toEqual([{ limit: 1 }]);
  });

  /** A lineup of numbered channels followed by channels with no number, as the server orders them. */
  const mixed = (numbered: number, plain: number) => [
    ...lineupOf(numbered),
    ...Array.from({ length: plain }, (_, i) => channelOf(`u-${i + 1}`, `Plain ${i + 1}`)),
  ];
  const gate = () => {
    let open = () => {};
    server().gate = new Promise<void>((resolve) => (open = resolve));
    return () => {
      server().gate = null;
      open();
    };
  };

  it("finds the last channel by its place, whatever the channels' numbers are", async () => {
    // A hundred numbered channels, then five with no number: the last is one of those.
    api.server = listServer(mixed(100, 5));
    const { result } = open("ch-1");
    await waitFor(() => expect(result.current.downId).toBe("u-5"));
    expect(asked().at(-1)).toEqual({ limit: 1, offset: 104 });

    // No channel has a number: channel down from the first still goes to the last.
    api.server = listServer(mixed(0, 20));
    const plain = open("u-1");
    await waitFor(() => expect(plain.result.current.downId).toBe("u-20"));
    expect(plain.result.current.upId).toBe("u-2");

    // And back: up from the last is the first.
    const back = open("u-20");
    await waitFor(() => expect(back.result.current.upId).toBe("u-1"));
  });

  it("finds the last channel of a lineup that got shorter since it was counted", async () => {
    // Counted at 200,000; by the time its end is asked for, it has 150,000.
    const whole = server().channelList;
    server().channelList = async (query = {}, signal) => {
      if (query.offset !== undefined) server().channels.length = 150_000;
      return whole(query, signal);
    };
    const { result } = open("ch-1");
    await waitFor(() => expect(result.current.downId).toBe("ch-150000"));
    // The place asked for is past the end now: the page before it is the last.
    expect(
      asked()
        .slice(-2)
        .map((query) => Object.keys(query).sort()),
    ).toEqual([
      ["limit", "offset"],
      ["cursor", "limit"],
    ]);
  });

  it("goes nowhere by the keys until it knows where a channel gone round the end to is", async () => {
    const { result, go } = open("ch-1");
    await waitFor(() => expect(result.current.downId).toBe("ch-200000"));
    const answer = gate();
    go("ch-200000");
    // The read around it is on its way. A second press must not go back to the first channel.
    expect(result.current.listed).toBeUndefined();
    expect(result.current.downId).toBeUndefined();
    expect(result.current.upId).toBeUndefined();
    // The channel itself was read as the lineup's last: its name and number are there at once.
    expect(result.current.channel?.name).toBe("Channel 200000");
    answer();
    await waitFor(() => expect(result.current.downId).toBe("ch-199999"));
    expect(result.current.upId).toBe("ch-1");
  });

  it("does not take the first channel read on an earlier visit for where the keys go when the lists cannot be read", async () => {
    const queryClient = new QueryClient();
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
    );
    const earlier = renderHook(() => useFirstChannel(), { wrapper });
    await waitFor(() => expect(earlier.result.current.data?.id).toBe("ch-1"));
    const whole = server().channelList;
    server().channelList = async (query = {}, signal) => {
      if (query.around) throw new Error("offline");
      return whole(query, signal);
    };
    const { result } = renderHook(() => useChannelLineup("ch-500"), { wrapper });
    await waitFor(() => expect(result.current.isError).toBe(true), { timeout: 5000 });
    expect(result.current.upId).toBeUndefined();
    expect(result.current.downId).toBeUndefined();
    expect(result.current.hasLineup).toBe(false);
  });

  it("keeps the playing channel while the lists are read again around one that is gone", async () => {
    const { result, go, queryClient } = open("ch-1000");
    await waitFor(() => expect(result.current.listed).toBe(true));
    go("ch-1001");
    go("ch-1002");
    expect(result.current.channel?.name).toBe("Channel 1002");
    // The channel the stretch was read around is taken out of the lineup; the lists are read again.
    server().channels.splice(999, 1);
    // The read around the playing channel that follows is held up.
    let answer = () => {};
    const held = new Promise<void>((resolve) => (answer = resolve));
    let reAsked = false;
    const whole = server().channelList;
    server().channelList = async (query = {}, signal) => {
      if (query.around === "ch-1002") {
        reAsked = true;
        await held;
      }
      return whole(query, signal);
    };
    void queryClient.invalidateQueries({ queryKey: ["tv"] });
    await waitFor(() => expect(reAsked).toBe(true));
    // The lists no longer say where it is, and the player is not left without its channel.
    expect(result.current.channel?.name).toBe("Channel 1002");
    answer();
    await waitFor(() => expect(result.current.downId).toBe("ch-1001"));
    expect(result.current.channel?.name).toBe("Channel 1002");
    expect(result.current.listed).toBe(true);
  });

  it("reads around a channel jumped to at once, cutting short the read it no longer needs", async () => {
    const { result, go } = open("ch-1000");
    await waitFor(() => expect(result.current.listed).toBe(true));
    const answer = gate();
    // Near the end of the stretch: the read-on starts, and is held up.
    go("ch-1004");
    await waitFor(() => expect(asked()).toHaveLength(2));
    // Meanwhile the viewer picks a channel far away.
    go("ch-90000");
    await waitFor(() => expect(asked().at(-1)).toEqual({ around: "ch-90000", limit: 11 }));
    answer();
    await waitFor(() => expect(result.current.upId).toBe("ch-90001"));
  });

  it("goes round a lineup of two, holds one of eleven whole, and reads an end of one of twelve", async () => {
    api.server = listServer(lineupOf(2));
    const two = open("ch-1");
    await waitFor(() => expect(two.result.current.upId).toBe("ch-2"));
    expect(two.result.current.downId).toBe("ch-2");
    expect(asked()).toHaveLength(1);

    api.server = listServer(lineupOf(11));
    const eleven = open("ch-11");
    await waitFor(() => expect(eleven.result.current.upId).toBe("ch-1"));
    expect(eleven.result.current.downId).toBe("ch-10");
    expect(asked()).toHaveLength(1);

    api.server = listServer(lineupOf(12));
    const twelve = open("ch-12");
    await waitFor(() => expect(twelve.result.current.upId).toBe("ch-1"));
    expect(twelve.result.current.downId).toBe("ch-11");
    expect(asked()).toEqual([{ around: "ch-12", limit: 11 }, { limit: 1 }]);
  });

  it("says it is still finding out where a channel the lists do not hold gives way to", async () => {
    const answer = gate();
    const { result } = open("gone");
    expect(result.current.resolvingFirst).toBe(true);
    answer();
    await waitFor(() => expect(result.current.firstId).toBe("ch-1"));
    expect(result.current.resolvingFirst).toBe(false);
  });
});
