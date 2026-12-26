import { describe, expect, it } from "vitest";
import { RequestLimiter } from "./requestLimiter";

/** Lets a finished task hand its place to the next. */
const tick = () => new Promise((resolve) => setTimeout(resolve, 0));

/** A task that ends when told to, and says when it started. */
function task(name: string, started: string[]) {
  let finish!: () => void;
  const done = new Promise<void>((resolve) => {
    finish = resolve;
  });
  return {
    run: async () => {
      started.push(name);
      await done;
      return name;
    },
    finish: () => finish(),
  };
}

describe("RequestLimiter", () => {
  it("runs at most its limit at once, the most urgent first, in order within one priority", async () => {
    const limiter = new RequestLimiter(2);
    const started: string[] = [];
    const tasks = Object.fromEntries(
      ["a", "b", "ahead1", "ahead2", "screen"].map((name) => [name, task(name, started)]),
    );
    const results = [
      limiter.run(tasks.a!.run, { priority: 0 }),
      limiter.run(tasks.b!.run, { priority: 0 }),
      limiter.run(tasks.ahead1!.run, { priority: 1 }),
      limiter.run(tasks.ahead2!.run, { priority: 1 }),
      limiter.run(tasks.screen!.run, { priority: 0 }),
    ];
    // A task starts a moment after its turn comes.
    await tick();
    expect(started).toEqual(["a", "b"]);
    expect(limiter.load).toEqual({ running: 2, waiting: 3 });

    tasks.a!.finish();
    await results[0];
    await tick();
    // What is on screen goes before what is read ahead, though it came later.
    expect(started).toEqual(["a", "b", "screen"]);
    tasks.b!.finish();
    tasks.screen!.finish();
    await Promise.all([results[1], results[4]]);
    await tick();
    expect(started).toEqual(["a", "b", "screen", "ahead1", "ahead2"]);
    tasks.ahead1!.finish();
    tasks.ahead2!.finish();
    await Promise.all(results);
  });

  it("drops a waiting task whose signal aborts, without running it", async () => {
    const limiter = new RequestLimiter(1);
    const started: string[] = [];
    const first = task("first", started);
    const left = task("left", started);
    const after = task("after", started);
    const controller = new AbortController();
    const running = limiter.run(first.run);
    const dropped = limiter.run(left.run, { signal: controller.signal });
    const next = limiter.run(after.run);

    await tick();
    controller.abort();
    await expect(dropped).rejects.toBeDefined();
    first.finish();
    after.finish();
    await Promise.all([running, next]);
    expect(started).toEqual(["first", "after"]);
  });

  it("makes a waiting task more urgent by its key", async () => {
    const limiter = new RequestLimiter(1);
    const started: string[] = [];
    const first = task("first", started);
    const ahead = task("ahead", started);
    const other = task("other", started);
    const running = limiter.run(first.run);
    const raised = limiter.run(ahead.run, { priority: 1, key: "block-3" });
    const plain = limiter.run(other.run, { priority: 0 });
    limiter.raise("block-3", 0);
    await tick();
    first.finish();
    await running;
    await tick();
    // Raised to the same priority, it keeps its place: it came first.
    expect(started).toEqual(["first", "ahead"]);
    ahead.finish();
    other.finish();
    await Promise.all([raised, plain]);
  });

  it("frees the place of a task that throws before it returns a promise", async () => {
    const limiter = new RequestLimiter(1);
    const broken = limiter.run(() => {
      throw new Error("broken");
    });
    await expect(broken).rejects.toThrow("broken");
    await expect(limiter.run(async () => "next")).resolves.toBe("next");
  });
});
