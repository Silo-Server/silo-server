import { QueryClient } from "@tanstack/react-query";
import { beforeEach, describe, expect, it } from "vitest";
import {
  judgeLineupRevision,
  lineupKeyOf,
  lineupRevisionOf,
  pushLineupRevision,
  takeLineupTicket,
} from "./tvRevision";

const P = "profile-1";
let queryClient: QueryClient;
beforeEach(() => {
  queryClient = new QueryClient();
});
const ticket = () => takeLineupTicket(queryClient, P);
const judge = (t: ReturnType<typeof ticket>, revision: string) =>
  judgeLineupRevision(queryClient, P, t, revision);

describe("the lineup revision rule", () => {
  it("takes the first revision it hears as a baseline, which moves no key", () => {
    // Two reads start before any revision is known; they answer two revisions.
    const a = ticket();
    const b = ticket();
    expect(judge(b, "rev-1")).toBe("current");
    expect(lineupKeyOf(queryClient, P)).toBe("?");
    // The second was started in the same generation: the server moved since.
    expect(judge(a, "rev-2")).toBe("newer");
    expect(lineupRevisionOf(queryClient, P)).toBe("rev-2");
    expect(lineupKeyOf(queryClient, P)).toBe("rev-2");
  });

  it("A and B asked at rev-1; A answers rev-2, then B answers rev-1 late: B is older news", () => {
    judge(ticket(), "rev-1");
    const a = ticket();
    const b = ticket();
    expect(judge(a, "rev-2")).toBe("newer");
    expect(judge(b, "rev-1")).toBe("older");
    expect(lineupRevisionOf(queryClient, P)).toBe("rev-2");
    // B is read again: its new ticket is of the current generation.
    expect(judge(ticket(), "rev-2")).toBe("current");
  });

  it("A and B asked at rev-1; B answers rev-1 first, then A rev-2: A moves the revision", () => {
    judge(ticket(), "rev-1");
    const a = ticket();
    const b = ticket();
    expect(judge(b, "rev-1")).toBe("current");
    expect(judge(a, "rev-2")).toBe("newer");
    expect(lineupRevisionOf(queryClient, P)).toBe("rev-2");
  });

  it("follows two servers that briefly disagree one round trip at a time, never twice for one read", () => {
    judge(ticket(), "rev-2");
    // A read that reaches a server still on rev-1 moves the revision back once...
    const late = ticket();
    const other = ticket();
    expect(judge(late, "rev-1")).toBe("newer");
    // ...and a read started before that move cannot move it again.
    expect(judge(other, "rev-2")).toBe("older");
    // Once the servers agree, the next read settles it.
    expect(judge(ticket(), "rev-2")).toBe("newer");
    expect(judge(ticket(), "rev-2")).toBe("current");
  });

  it("takes an event's revision as it comes, a change only of one it held", () => {
    pushLineupRevision(queryClient, P, "rev-1");
    expect(lineupKeyOf(queryClient, P)).toBe("?");
    const before = ticket();
    pushLineupRevision(queryClient, P, "rev-2");
    expect(lineupKeyOf(queryClient, P)).toBe("rev-2");
    // A read begun before the event that answers the older lineup is older news.
    expect(judge(before, "rev-1")).toBe("older");
  });
});
