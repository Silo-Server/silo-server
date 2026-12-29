/**
 * Runs at most `limit` tasks at a time, the most urgent first. A task waiting
 * its turn whose signal aborts leaves the queue without running; a running one
 * is the task's own to stop. A key names a task so it can be made more urgent
 * while it waits: a block read early as a neighbour that comes on screen.
 *
 * Lower priority numbers go first; tasks of one priority go in the order they
 * came.
 */
export class RequestLimiter {
  private running = 0;
  private order = 0;
  private readonly waiting: Waiting[] = [];

  constructor(private readonly limit: number) {}

  run<T>(
    task: () => Promise<T>,
    options: { priority?: number; signal?: AbortSignal; key?: string } = {},
  ): Promise<T> {
    const { priority = 0, signal, key } = options;
    if (signal?.aborted) return Promise.reject(abortReason(signal));
    return new Promise<T>((resolve, reject) => {
      const entry: Waiting = {
        priority,
        order: this.order++,
        key,
        start: () => {
          signal?.removeEventListener("abort", onAbort);
          this.running++;
          // A task that throws before it returns a promise frees its place too.
          Promise.resolve()
            .then(task)
            .then(resolve, reject)
            .finally(() => {
              this.running--;
              this.next();
            });
        },
      };
      const onAbort = () => {
        const index = this.waiting.indexOf(entry);
        if (index < 0) return;
        this.waiting.splice(index, 1);
        reject(abortReason(signal!));
      };
      signal?.addEventListener("abort", onAbort, { once: true });
      this.waiting.push(entry);
      this.next();
    });
  }

  /** Moves the waiting task of `key` up to `priority`, when that is more urgent. */
  raise(key: string, priority: number) {
    for (const entry of this.waiting) {
      if (entry.key === key && entry.priority > priority) entry.priority = priority;
    }
  }

  /** How many tasks run and wait: for tests and measurements. */
  get load(): { running: number; waiting: number } {
    return { running: this.running, waiting: this.waiting.length };
  }

  private next() {
    while (this.running < this.limit && this.waiting.length > 0) {
      let best = 0;
      for (let index = 1; index < this.waiting.length; index++) {
        const entry = this.waiting[index]!;
        const held = this.waiting[best]!;
        if (
          entry.priority < held.priority ||
          (entry.priority === held.priority && entry.order < held.order)
        ) {
          best = index;
        }
      }
      const [entry] = this.waiting.splice(best, 1);
      entry!.start();
    }
  }
}

interface Waiting {
  priority: number;
  order: number;
  key?: string;
  start: () => void;
}

function abortReason(signal: AbortSignal): unknown {
  return signal.reason ?? new DOMException("Aborted", "AbortError");
}
