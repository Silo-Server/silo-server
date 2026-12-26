// Whether the player offers recaps at all: a library that is off, a read not yet answered or
// failed, and a server that writes none.
import { QueryClient } from "@tanstack/react-query";
import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2, V2ProblemError } from "@/api/v2/request";

import {
  CHIP,
  OPEN_BUTTON,
  POST,
  READ,
  calls,
  closedRead,
  lastSeasonRange,
  previouslyAsks,
  readAnswered,
  renderCompanion,
  serve,
} from "./recaps.test-support";

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));

beforeEach(() => {
  vi.mocked(v2).mockReset();
});

describe("a library that is off", () => {
  it("shows Just said alone, with no tabs and no start chip", async () => {
    serve({
      read: () => ({ ...closedRead, previously: { state: "off" }, last_season: { state: "off" } }),
    });
    const user = userEvent.setup();
    const { client } = renderCompanion();
    await readAnswered();

    await user.click(await screen.findByRole("button", OPEN_BUTTON));

    expect(await screen.findByRole("heading", { name: "Just said" })).toBeInTheDocument();
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(screen.queryAllByRole("tab"), "tabs for a library that is off").toHaveLength(0);
    expect(
      screen.queryByRole("button", { name: CHIP }),
      "the chip of a library that is off",
    ).toBeNull();
  });
});

// The recap read says whether the library is off. Until it has answered, the library may be off,
// and a recap asked of it is refused with 409: only Just said is offered.
describe("a library whose state is not yet known", () => {
  it("offers recaps only once the read shows the library on", async () => {
    let answer!: (read: unknown) => void;
    const pending = new Promise((resolve) => {
      answer = resolve;
    });
    serve({ read: () => pending });
    const user = userEvent.setup();
    renderCompanion();

    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    await waitFor(() => expect(calls(READ).length).toBeGreaterThan(0));

    expect(await screen.findByRole("heading", { name: "Just said" })).toBeInTheDocument();
    expect(screen.queryAllByRole("tab"), "tabs while the read is pending").toHaveLength(0);

    answer(closedRead);

    expect(await screen.findByRole("tab", { name: "Previously on" })).toBeInTheDocument();
  });

  it("offers no recaps when the read failed", async () => {
    serve({
      read: () => {
        throw new Error("read failed");
      },
    });
    const user = userEvent.setup();
    const { client } = renderCompanion();

    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    await waitFor(() => expect(calls(READ).length).toBeGreaterThan(0));
    await waitFor(() => expect(client.isFetching()).toBe(0));

    expect(await screen.findByRole("heading", { name: "Just said" })).toBeInTheDocument();
    expect(screen.queryAllByRole("tab"), "tabs after the read failed").toHaveLength(0);
    expect(calls(POST), "recap requests after the read failed").toHaveLength(0);
  });
});

// The query client keeps a read fresh for 2 minutes and cached for 10 (query-client.ts), so a viewer
// who comes back to the file finds the answer of the earlier visit. An admin may have opted the
// library out since: that answer counts once the read has been made again on this visit.
describe("a library answered on an earlier visit", () => {
  /** A client that holds the earlier visit's "on" answer, fresh for `staleTime` milliseconds. */
  async function afterAnEarlierVisit(staleTime: number) {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime } } });
    serve();
    const earlier = renderCompanion({}, { client });
    await readAnswered();
    earlier.unmount();
    return client;
  }

  it("offers recaps only once the read is made again", async () => {
    const client = await afterAnEarlierVisit(2 * 60_000);
    const reads = calls(READ).length;
    let answer!: (read: unknown) => void;
    const pending = new Promise((resolve) => {
      answer = resolve;
    });
    serve({ read: () => pending });
    const user = userEvent.setup();
    renderCompanion({}, { client });

    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    expect(await screen.findByRole("heading", { name: "Just said" })).toBeInTheDocument();
    expect(
      screen.queryAllByRole("tab"),
      "tabs from an earlier visit's answer while the read is pending",
    ).toHaveLength(0);
    await waitFor(() =>
      expect(calls(READ).length, "reads after the earlier visit").toBeGreaterThan(reads),
    );

    answer(closedRead);

    expect(await screen.findByRole("tab", { name: "Previously on" })).toBeInTheDocument();
  });

  it("offers no recaps when the read made again failed", async () => {
    const client = await afterAnEarlierVisit(0);
    const reads = calls(READ).length;
    const requests = calls(POST).length;
    serve({
      read: () => {
        throw new Error("read failed");
      },
    });
    const user = userEvent.setup();
    renderCompanion({}, { client });

    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    await waitFor(() =>
      expect(calls(READ).length, "reads after the earlier visit").toBeGreaterThan(reads),
    );
    await waitFor(() => expect(client.isFetching()).toBe(0));

    expect(await screen.findByRole("heading", { name: "Just said" })).toBeInTheDocument();
    expect(
      screen.queryAllByRole("tab"),
      "tabs from an earlier visit's answer after the read failed",
    ).toHaveLength(0);
    expect(calls(POST), "recap requests after the read failed").toHaveLength(requests);
  });
});

// Once a read has answered, a later read that fails (a node restarting while a recap is being
// written) leaves recaps as that answer set them. The chip stays mounted, so the recap request the
// server refused is not asked for again.
describe("a library whose read answered and then failed", () => {
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("keeps offering recaps and asks for a refused recap no second time", async () => {
    let reads = 0;
    serve({
      // Last season is being written, so the read is made again every 3 seconds; the second read fails.
      read: () => {
        if (++reads === 2) throw new Error("read failed");
        return {
          ...closedRead,
          previously: { state: "not_started" },
          last_season: { state: "preparing", range: lastSeasonRange },
        };
      },
      recap: () => {
        throw new V2ProblemError(POST, {
          type: "https://siloserver.org/docs/api/v2/problems/status_409",
          title: "Refused",
          status: 409,
          detail: "Refused.",
        } as never);
      },
    });
    renderCompanion({}, { staleTime: Infinity });
    fireEvent.click(await screen.findByRole("button", OPEN_BUTTON));
    await screen.findByRole("tab", { name: "Previously on" });
    await waitFor(() => expect(previouslyAsks()).toHaveLength(1));

    await act(() => vi.advanceTimersByTimeAsync(3_000));
    await waitFor(() => expect(calls(READ)).toHaveLength(2));
    await act(() => vi.advanceTimersByTimeAsync(0));

    expect(
      screen.queryByRole("tab", { name: "Previously on" }),
      "the Previously on tab after a later read failed",
    ).not.toBeNull();

    await act(() => vi.advanceTimersByTimeAsync(3_000));
    await waitFor(() => expect(calls(READ)).toHaveLength(3));
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(previouslyAsks(), "requests for the recap the server refused").toHaveLength(1);
  });
});

describe("a server that writes no recaps", () => {
  it("shows Just said alone, with no tabs and no recap read", async () => {
    serve({ recaps: false });
    const user = userEvent.setup();
    const { client } = renderCompanion();

    await user.click(await screen.findByRole("button", OPEN_BUTTON));

    expect(await screen.findByRole("heading", { name: "Just said" })).toBeInTheDocument();
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(screen.queryAllByRole("tab"), "tabs without recaps").toHaveLength(0);
    expect(calls(READ), "recap reads without recaps").toHaveLength(0);
  });
});
