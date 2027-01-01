/**
 * Reads a file as closed HTTP ranges, several at a time, for Mediabunny's public `CustomSource`.
 *
 * One HTTP connection to a long, lossy link moves a fraction of what the link can carry. The
 * reader keeps up to 4 ranges in flight, 2 where one HTTP/2 or HTTP/3 connection carries them all,
 * and a read-ahead of about 32 MiB past every read.
 * Mediabunny, with its own cache off and no prefetch, calls `read(start, end)` for exactly the
 * bytes it needs; the answer is the bytes when one stored chunk holds them, else a stream that
 * yields them in order as the ranges land. Nothing else crosses: the reader imports no Mediabunny
 * type, so a worker on the other side of a `MessagePort` could run it unchanged.
 *
 * A stretch is a run of bytes the reader fetches forward from one start, the unit the rules
 * apply to. A read no stretch covers starts one; a read inside a stretch raises its target to
 * `floorEnd`. The open's range is 1 MiB. Each later stretch's first range is the warm head, 4 MiB
 * from the plan's own URL; every other range is 2 MiB, or 8 MiB and alone where one connection
 * carries them all and the stretch is 16 MiB past its reads. A stretch plans a range only when one
 * that size is missing below its target, when held bytes or the file's end close the gap below it,
 * or when a waiting read needs the gap; so its read-ahead can stop up to one range short of the
 * target until the reads move it on. At most 3 ranges use the stripe URL at once; a fourth goes
 * to the plan's own URL, whose connection is already open. A stretch holds at most 4 of its own
 * ranges that are in flight or landed ahead of both a byte it still misses and its furthest read;
 * bytes another stretch fetched never count. Stretches waiting for a slot are served in arrival
 * order.
 *
 * The store keeps one entry per range, in file order, and evicts whole entries past the budget:
 * first the entries the reads have passed, least recently used first, then the read-ahead no read
 * has reached, farthest first. An entry in flight, an entry ahead of its stretch's next missing
 * byte and furthest read and below its target, an entry within the read-ahead past one of the two
 * latest read positions, and an entry a waiting read still needs are never evicted. A read
 * position is where one sequential reader, such as one of the engine's packet pumps, reads next.
 *
 * `open()` sends its range and, when the stripe URL differs from the plan's own URL, a 1-byte
 * probe of it, before Mediabunny reads anything, and settles on the range's answer alone. A
 * whole-file `200` means the server ignores `Range`, and the caller reads the file with
 * Mediabunny's stock `UrlSource` instead. No request repeats byte 0. Every range goes
 * to the plan's own URL until the probe answers a matching `206` with no HTTP/2 or HTTP/3 report;
 * only then do ranges use the stripe URL. An HTTP/2 or HTTP/3 answer means one connection carries
 * every request, so stripes gain nothing; a probe the stripe URL refuses, fails or leaves silent
 * keeps every range on the plan's own URL. When the server names the plan's own URL as the stripe
 * URL, as it does for a proxy node and for the page's own origin, there is one URL, no stripe
 * and no probe: every range goes to that URL.
 *
 * From `open()`, and again from each seek, until playback can start (`readAhead()`), the reader
 * holds its read-ahead: a range starts only when a waiting read needs it. Playback waits on a few
 * reads in turn (at a start the header, the index and the first cluster, then the clusters at the
 * position), and on a slow link any other range takes bandwidth from them. A waiting read always
 * gets its ranges, so a start that never becomes playable still reads on. Until `start()`, a range
 * that continues the open's ends where the read does, and `start()` retires the open's stretches,
 * so a resume reads nothing more of the file's start. A file with no index, or with clusters of
 * unknown size, is read through to find the position, and there every step would cost a round
 * trip: the hold ends for a stretch once more than `MAX_HELD_READS` of its reads each waited for a
 * range.
 *
 * At a seek (`seek()`), every stream handed out before it errors with `READ_CANCELLED`, which
 * rejects the reads Mediabunny holds; until `seek()` resolves, one macrotask later, every
 * `read()` throws it, so the reads Mediabunny restarts from its queue fail too. Old stretches stop
 * planning and serve no later read; their ranges run to their end, but for an 8 MiB one that owes
 * more than 2 MiB, which the seek aborts, and their bytes stay. A read made after the seek that
 * waits on bytes no request covers, with every slot held, aborts one range planned before it, once
 * per read, one at a time; a read that overlaps one already charged shares its abort. The range
 * owes the most bytes of those no waiting read needs, and is no range from byte 0 that has sent
 * nothing. Each slot that frees goes first to the read's stretch, for a range that reaches the
 * read, until it waits on no unrequested byte; no other read is charged until then.
 */
import { ahead, chooseVictim, owed, ownRanges } from "./rangeReclaim";
import {
  probeStripeUrl,
  readRange,
  sharesConnection,
  type MeteredFetch,
  type RangeTransport,
  type RetryDelay,
  type TransportRange,
} from "./rangeRequest";

/**
 * The size of one range, and the least a stretch waits to have missing below its target before it
 * plans one; `rangeBytes()` may pick the larger size below. A range is cut at its stretch's target,
 * the file's end and held bytes.
 */
const RANGE_BYTES = 2 * 2 ** 20;
/**
 * The size of a range where one connection carries them all and its stretch is already
 * `STEADY_AHEAD_BYTES` past its reads: small ranges gain nothing there, and each one costs the
 * server a request. A stretch has only one in flight at a time, and a seek aborts it (`start()`).
 */
const STEADY_RANGE_BYTES = 8 * 2 ** 20;
const STEADY_AHEAD_BYTES = 16 * 2 ** 20;
/** The most ranges in flight across the reader, the warm head included. */
const MAX_RANGES_IN_FLIGHT = 4;
/** The same where one HTTP/2 or HTTP/3 connection carries them all: one arrives, one is asked for. */
const MAX_RANGES_IN_FLIGHT_SHARED = 2;
/** The most ranges one stretch holds in flight or landed ahead of it (`ahead()`). */
const MAX_RANGES_PER_STRETCH = 4;
/** The open's one range, sent before the player says where it starts: a header, not a head start. */
const OPEN_HEAD_BYTES = 2 ** 20;
/** The warm head: what each later stretch reads first, from the plan's own URL. */
const WARM_HEAD_BYTES = 4 * 2 ** 20;
/** The reads of one stretch that may each wait for a range before the hold ends for it. */
const MAX_HELD_READS = 8;
/** The most non-head ranges in flight on the stripe URL; the next one goes to the plan's own URL. */
const MAX_STRIPE_URL_RANGES = MAX_RANGES_IN_FLIGHT - 1;
/** The read-ahead past every read. */
const READ_AHEAD_BYTES = 32 * 2 ** 20;
/**
 * Mediabunny joins a read that starts up to 128 KiB past a running read's end to that read
 * (`gapTolerance` in its `ReadOrchestrator`), so the reader never sees it.
 */
const JOIN_WINDOW_BYTES = 128 * 2 ** 10;
/**
 * The read positions the store keeps read-ahead for: the engine reads with two packet pumps,
 * video and audio, and after a seek the video pump starts at the keyframe before the position,
 * behind the audio pump.
 */
const READ_POSITIONS = 2;

/**
 * The end a read of `[start, end)` raises its stretch's target to, before the cap at the file's
 * end. It anchors at the read's end rather than its start, so it covers every read Mediabunny
 * joins to this one. `start` is unused; a measurement patch can anchor there instead.
 */
function floorEnd(_start: number, end: number): number {
  return end + READ_AHEAD_BYTES + JOIN_WINDOW_BYTES;
}

/** The one error every stale stream, every read during a seek and every read after `dispose()` fails with. */
export const READ_CANCELLED = new Error("The read was cancelled by a seek");

export interface RangeReaderOptions {
  /** The plan's own stream URL, which carries the open's range and the warm heads. */
  url: string;
  /** The URL that carries up to 3 other ranges at once; the plan's URL when there is one URL. */
  stripeUrl: string;
  requestInit: { headers: Record<string, string>; cache?: RequestCache };
  /** The store's budget in bytes. */
  storeBytes: number;
  getRetryDelay: RetryDelay;
  /** `fetch` counts each response into the one run the reader gives it. */
  metered: MeteredFetch;
}

export type OpenResult = { mode: "ranged"; size: number } | { mode: "ignores-range" };

export interface Stretch {
  start: number;
  /** The end of the bytes the stretch fetches, at most the file's size. */
  target: number;
  /** The first byte from `start` on that has not landed; it only moves forward. */
  delivered: number;
  /** The furthest end of the reads made in it: the read-ahead starts there. */
  read: number;
  /** The seek count it started at; it serves reads and plans ranges only while that is the latest. */
  seek: number;
  /** True once its first range, the warm head, has been planned. */
  headed: boolean;
  inFlight: number;
  /** Its reads during the hold that no range covered when they were made. */
  heldReads: number;
  /** Its entries in the store. */
  entries: number;
  retired: boolean;
}

/** One range and its bytes: in flight until it ends, then a store entry. */
export interface Entry extends TransportRange {
  stretch: Stretch;
  head: boolean;
  chunks: Uint8Array[];
  /** Where each chunk starts in the file. */
  offsets: number[];
  received: number;
  inFlight: boolean;
  controller: AbortController;
  /** When a landing or a read last used the entry, for eviction. */
  used: number;
  /** The seek count when its range was planned: a range from before the latest seek is old. */
  seek: number;
}

/** A stream handed out by `read()`, still owed `[position, end)`. */
export interface Demand {
  position: number;
  end: number;
  controller: ReadableStreamDefaultController<Uint8Array>;
  /** True once an abort was made to free a slot for it; a read is charged at most once. */
  charged: boolean;
  /** The stretch whose target the read raised, which plans the read's bytes. */
  stretch: Stretch;
}

export class RangeReader {
  private readonly transport: RangeTransport;
  private readonly storeBytes: number;
  /** The file's size, known once `open()` resolves ranged. */
  private size: number | null = null;
  private readonly entries: Entry[] = [];
  /** Bytes received across the entries, in flight or not. */
  private held = 0;
  private clock = 0;
  private readonly stretches: Stretch[] = [];
  /** Stretches that want a range and wait for a slot, in arrival order. */
  private queue: Stretch[] = [];
  private readonly demands = new Set<Demand>();
  /**
   * Since the latest seek, where each sequential reader reads next: the furthest end of its
   * reads, the most recently moved first, at most `READ_POSITIONS`.
   */
  private positions: number[] = [];
  private active = 0;
  /** The read `reclaim()` aborted a range for, while it waits on a byte no request covers. */
  private reclaimFor: Demand | null = null;
  private stripesInFlight = 0;
  /** True once the probe shows the stripe URL answers ranges over separate connections. */
  private stripes = false;
  /**
   * True from `open()` and from each seek until `readAhead()`: only ranges a waiting read needs
   * start.
   */
  private holdAhead = false;
  /** True once the plan's URL answered over HTTP/2 or HTTP/3. */
  private shared = false;
  private seeks = 0;
  /** True from `seek()` until it resolves. */
  private barrier = false;
  private disposed = false;
  private readonly probeController = new AbortController();

  constructor(options: RangeReaderOptions) {
    this.transport = {
      planUrl: options.url,
      stripeUrl: options.stripeUrl,
      twoOrigins: options.stripeUrl !== options.url,
      requestInit: options.requestInit,
      fetch: options.metered.fetch,
      run: options.metered.newRun(),
      getRetryDelay: options.getRetryDelay,
      identity: null,
      stripeFailed: false,
    };
    this.storeBytes = options.storeBytes;
  }

  /**
   * Sends the open's range and, with two URLs, the probe, and settles on the range's answer:
   * `ranged` on its `206`, `ignores-range` on a whole-file `200`, which disposes the reader. The
   * probe runs on and turns the stripes on when it answers; a silent one holds nothing up. Rejects
   * when the range's answer is neither, or its transport fails past `getRetryDelay`.
   */
  open(): Promise<OpenResult> {
    const first = this.newStretch(0);
    first.target = OPEN_HEAD_BYTES;
    first.headed = true;
    this.holdAhead = true;
    return new Promise<OpenResult>((resolve, reject) => {
      let settled = false;
      const settle = (result: OpenResult | { error: unknown }) => {
        if (settled) return;
        settled = true;
        if ("error" in result) {
          this.dispose();
          reject(result.error);
          return;
        }
        if (result.mode === "ignores-range") this.dispose();
        resolve(result);
      };
      this.startRange(first, 0, OPEN_HEAD_BYTES, true, () => {
        if (settled) return;
        const size = this.transport.identity!.total;
        this.size = size;
        first.target = Math.min(first.target, size);
        settle({ mode: "ranged", size });
        this.schedule();
      }).then(
        (whole) => {
          if (!whole) settle({ mode: "ignores-range" });
        },
        (error: unknown) => settle({ error }),
      );
      if (this.transport.twoOrigins) {
        void probeStripeUrl(this.transport, this.probeController.signal).then((usable) => {
          this.stripes = usable;
        });
      }
    });
  }

  /**
   * `[start, end)` as bytes when one stored chunk holds it, else as a stream that yields it in
   * order and closes. Throws `READ_CANCELLED` while a seek's barrier holds and after `dispose()`.
   */
  read(start: number, end: number): Uint8Array | ReadableStream<Uint8Array> {
    if (this.disposed || this.barrier) throw READ_CANCELLED;
    if (this.size === null) throw new Error("RangeReader.read() before open() resolved ranged");
    const stretch = this.askFor(start, end);
    if (this.holdAhead && this.nextMissing(start).start < end) stretch.heldReads++;
    const whole = this.landedView(start, end);
    if (whole && whole.length === end - start) return whole;
    let demand: Demand;
    return new ReadableStream<Uint8Array>({
      start: (controller) => {
        demand = { position: start, end, controller, charged: false, stretch };
        this.demands.add(demand);
        this.feed(demand);
        // `askFor()` planned before the demand existed; a gap short of a whole range waits for it.
        if (this.demands.has(demand)) this.schedule();
      },
      // The range keeps running for the next read; only this demand goes.
      cancel: () => {
        this.demands.delete(demand);
      },
    });
  }

  /**
   * The first start, and the part of a seek it shares: the stretches so far stop planning and serve
   * no later read, so a resume reads nothing more of the file's start. Their bytes stay. Their
   * ranges keep running, but for one that owes more than `RANGE_BYTES`, a steady one: a read late
   * in it would wait for everything before, and any other would share the link with it.
   */
  start(): void {
    this.seeks++;
    this.positions = [];
    for (const entry of this.entries) {
      if (entry.inFlight && !entry.head && owed(entry) > RANGE_BYTES) entry.controller.abort();
    }
    for (const stretch of [...this.stretches]) this.retireIfDone(stretch);
  }

  /** Ends the hold: playback can start, so read-ahead may take its share of the link. */
  readAhead(): void {
    if (!this.holdAhead) return;
    this.holdAhead = false;
    for (const stretch of this.stretches) {
      if (stretch.seek !== this.seeks) continue;
      const reach = Math.min(this.size!, floorEnd(stretch.read, stretch.read));
      stretch.target = Math.max(stretch.target, reach);
    }
    this.schedule();
  }

  /**
   * Starts the hold again, errors every stream handed out so far with `READ_CANCELLED`, and leaves
   * the stretches behind as `start()` does. Until the promise resolves, one macrotask later, every
   * `read()` throws `READ_CANCELLED`: those are the old playback's reads, which Mediabunny restarts
   * from its queue once the held ones reject. A second seek before then starts a new barrier.
   */
  seek(): Promise<void> {
    this.holdAhead = true;
    this.barrier = true;
    this.queue = [];
    this.reclaimFor = null;
    for (const demand of this.demands) demand.controller.error(READ_CANCELLED);
    this.demands.clear();
    this.start();
    const seek = this.seeks;
    return new Promise((resolve) => {
      setTimeout(() => {
        if (this.seeks === seek) this.barrier = false;
        resolve();
      }, 0);
    });
  }

  /** Aborts every range and the probe, and errors every open stream. Later reads throw. */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.probeController.abort();
    for (const entry of this.entries) entry.controller.abort();
    for (const demand of this.demands) demand.controller.error(READ_CANCELLED);
    this.demands.clear();
    this.queue = [];
  }

  /**
   * A read of `[start, end)`: the stretch that covers it raises its target to `floorEnd`; a read
   * no stretch covers starts one. Returns the stretch.
   */
  private askFor(start: number, end: number): Stretch {
    const size = this.size!;
    const missing = this.nextMissing(start).start;
    let stretch: Stretch | null = null;
    for (const candidate of this.stretches) {
      // One from before a seek serves no read after it: following a short skip forward it would
      // fetch everything in between first, and playback would freeze behind it.
      if (candidate.seek !== this.seeks) continue;
      // A stretch covers the read from its start to its target, unless the read needs bytes
      // behind the stretch's next missing byte: those were evicted, and a new stretch fetches them.
      if (candidate.start > start || start > candidate.target || missing < candidate.delivered) {
        continue;
      }
      if (!stretch || candidate.start > stretch.start) stretch = candidate;
    }
    if (!stretch) stretch = this.newStretch(start);
    // During the hold a stretch covers little past its reads, so a read further on, such as a
    // resume one minute in, starts its own and fetches nothing in between.
    const reach = this.holds(stretch) ? end + WARM_HEAD_BYTES : floorEnd(start, end);
    stretch.target = Math.max(stretch.target, Math.min(size, reach));
    stretch.read = Math.max(stretch.read, end);
    this.moveReadPosition(start, end);
    for (const entry of this.entries) {
      if (entry.start < end && start < entry.end) entry.used = this.clock++;
    }
    // The reading stretch asks for a slot before the stretches it wakes, as a reading worker did.
    if (!this.queue.includes(stretch) && this.eligible(stretch)) this.queue.push(stretch);
    this.schedule();
    return stretch;
  }

  /**
   * A read that starts within `JOIN_WINDOW_BYTES` of a read position continues that reader and
   * moves its position to the read's end; Mediabunny reads a cluster's header and then its body,
   * which starts a few bytes before the header's end. The nearest position wins. Any other read
   * starts a position, and the one moved least recently past `READ_POSITIONS` goes. A position
   * also goes once the read that moved another reaches the end of its read-ahead: its reader may
   * have moved on, as a lone reader that jumps ahead does, and its read-ahead would then stay for
   * good. A read that joins a position ends none: it continues one pump, and the other pump's
   * position stays until a read starts a third. A far position an earlier read made ends no other:
   * no reader moves on from it.
   */
  private moveReadPosition(start: number, end: number): void {
    let nearest = -1;
    for (let index = 0; index < this.positions.length; index++) {
      const distance = Math.abs(start - this.positions[index]!);
      if (distance > JOIN_WINDOW_BYTES) continue;
      if (nearest < 0 || distance < Math.abs(start - this.positions[nearest]!)) nearest = index;
    }
    const position = nearest < 0 ? end : Math.max(end, this.positions[nearest]!);
    if (nearest >= 0) this.positions.splice(nearest, 1);
    this.positions.unshift(position);
    this.positions.length = Math.min(this.positions.length, READ_POSITIONS);
    // The two pumps read apart; a read that continues one of them shows nothing about the other, so
    // only a read that starts a position can end one.
    if (nearest >= 0) return;
    // Only the position this read moved can end another; a far one an earlier read made ends none.
    const moved = this.positions[0]!;
    this.positions = this.positions.filter(
      (behind, index) => index === 0 || moved < floorEnd(behind, behind),
    );
  }

  private newStretch(start: number): Stretch {
    const stretch: Stretch = {
      start,
      target: start,
      delivered: start,
      read: start,
      seek: this.seeks,
      headed: false,
      inFlight: 0,
      heldReads: 0,
      entries: 0,
      retired: false,
    };
    this.stretches.push(stretch);
    return stretch;
  }

  /** Starts ranges while a slot is free and a stretch wants one, in arrival order. */
  private schedule(): void {
    if (this.disposed || this.size === null) return;
    for (const stretch of this.stretches) {
      if (!this.queue.includes(stretch) && this.eligible(stretch)) this.queue.push(stretch);
    }
    while (this.active < this.slots() && this.queue.length > 0) {
      const { stretch, read } = this.takeNext();
      if (!this.eligible(stretch)) continue;
      this.startNext(stretch, read);
      if (this.eligible(stretch)) this.queue.push(stretch);
    }
    this.reclaim();
  }

  /** The most ranges in flight: fewer where one connection carries them and they gain nothing. */
  private slots(): number {
    const stripes = this.stripes && !this.transport.stripeFailed;
    return this.shared && !stripes ? MAX_RANGES_IN_FLIGHT_SHARED : MAX_RANGES_IN_FLIGHT;
  }

  /** The next stretch: `reclaimFor`'s, with its position, once it may plan; else the first. */
  private takeNext(): { stretch: Stretch; read?: number } {
    const read = this.reclaimFor;
    const index =
      read && this.stillNeeds(read)
        ? this.queue.findIndex((s) => s === read.stretch && this.eligible(s))
        : -1;
    if (index < 0) return { stretch: this.queue.shift()! };
    return { stretch: this.queue.splice(index, 1)[0]!, read: read!.position };
  }

  /** True while the read waits on a byte no request covers. */
  private stillNeeds(read: Demand): boolean {
    return this.demands.has(read) && this.nextMissing(read.position).start < read.end;
  }

  /**
   * With every slot held and no abort on its way, aborts the range `chooseVictim` picks for a read
   * made after the latest seek. A read is charged once, however many ranges it needs.
   */
  private reclaim(): void {
    if (this.reclaimFor && !this.stillNeeds(this.reclaimFor)) this.reclaimFor = null;
    if (this.active < this.slots() || this.reclaimFor) return;
    const pick = chooseVictim({
      seeks: this.seeks,
      stretches: this.stretches,
      entries: this.entries,
      demands: this.demands,
      maxOwn: MAX_RANGES_PER_STRETCH,
      nextMissing: (position) => this.nextMissing(position),
    });
    if (!pick) return;
    pick.read.charged = true;
    pick.victim.controller.abort();
    this.reclaimFor = pick.read;
  }

  /**
   * Whether the scheduler may plan the stretch's next range: it wants one, and with the hold on, a
   * waiting read needs it. `retireIfDone()` asks `wants()`, so a held stretch is not retired.
   */
  private eligible(stretch: Stretch): boolean {
    if (!this.wants(stretch)) return false;
    return !this.holds(stretch) || this.needed(stretch, true);
  }

  /** True while the hold keeps the stretch from reading ahead. */
  private holds(stretch: Stretch): boolean {
    return this.holdAhead && stretch.heldReads <= MAX_HELD_READS;
  }

  /**
   * True when a waiting read needs a byte at or past the stretch's next missing byte. With
   * `unplanned`, a read whose bytes have all landed or are in flight needs no range.
   */
  private needed(stretch: Stretch, unplanned = false): boolean {
    const gap = this.nextMissing(stretch.delivered);
    for (const demand of this.demands) {
      if (unplanned && this.nextMissing(demand.position).start >= demand.end) continue;
      if (gap.start < demand.end && demand.position < stretch.target) return true;
    }
    return false;
  }

  /**
   * How far past `position` the stretch's waiting reads reach, and the header Mediabunny reads next
   * after them; always past `position`, so a range that ends there is never empty.
   */
  private neededEnd(stretch: Stretch, position: number): number {
    let end = position;
    for (const demand of this.demands) {
      if (demand.position < stretch.target) end = Math.max(end, demand.end);
    }
    return end + JOIN_WINDOW_BYTES;
  }

  private wants(stretch: Stretch): boolean {
    if (stretch.retired || stretch.seek !== this.seeks) return false;
    const gap = this.nextMissing(stretch.delivered);
    if (gap.start >= stretch.target) return false;
    // Filling a hole that held bytes close, such as one a failed range left, is no read-ahead, and
    // only that moves the stretch on: the limit does not apply.
    const hole = gap.end < this.size! && gap.end <= stretch.target;
    if (!hole && ownRanges(this.entries, stretch) >= MAX_RANGES_PER_STRETCH) return false;
    // A whole range, a gap that held bytes or the file's end close below the target, or a byte a
    // waiting read needs. Otherwise each read that moves the target would plan a range its size.
    const bytes = this.rangeBytes(stretch, gap.start);
    if (bytes > RANGE_BYTES && stretch.inFlight > 0) return false;
    if (gap.end <= stretch.target || stretch.target - gap.start >= bytes) return true;
    return this.needed(stretch);
  }

  /** The size of the stretch's next range, from `start`, when it is not its warm head. */
  private rangeBytes(stretch: Stretch, start: number): number {
    const steady =
      this.slots() === MAX_RANGES_IN_FLIGHT_SHARED && start - stretch.read >= STEADY_AHEAD_BYTES;
    return steady ? STEADY_RANGE_BYTES : RANGE_BYTES;
  }

  /** Starts the stretch's next range at its first missing byte, or `read`'s if that falls short. */
  private startNext(stretch: Stretch, read?: number): void {
    const head = !stretch.headed;
    stretch.headed = true;
    // Before the first start, more of the file's start than a read asks for may never be played.
    const opening = this.holds(stretch) && this.seeks === 0 && !head;
    const end = (gap: { start: number; end: number }) =>
      Math.min(
        gap.start + (head ? WARM_HEAD_BYTES : this.rangeBytes(stretch, gap.start)),
        gap.end,
        stretch.target,
        opening ? this.neededEnd(stretch, gap.start) : Infinity,
      );
    let gap = this.nextMissing(stretch.delivered);
    const wanted = read === undefined ? null : this.nextMissing(read);
    if (wanted && wanted.start >= end(gap)) gap = wanted;
    void this.startRange(stretch, gap.start, end(gap), head).catch(() => {});
  }

  /**
   * Starts one range and records it in the store. Resolves false when the plan's URL ignores
   * `Range`; rejects when the range fails or is aborted. The reader's bookkeeping is done either
   * way, before the promise settles.
   */
  private startRange(
    stretch: Stretch,
    start: number,
    end: number,
    head: boolean,
    onResponse?: () => void,
  ): Promise<boolean> {
    // At most three ranges use the stripe URL once the probe has turned it on; the next one rides
    // the plan's own URL, whose connection is already open.
    const stripe = this.stripes && !head && this.stripesInFlight < MAX_STRIPE_URL_RANGES;
    const entry: Entry = {
      start,
      end,
      stripe,
      // A range a seek has moved on from serves only a read that waits on its bytes.
      serving: () => stretch.seek === this.seeks || this.waitedOn(entry),
      waitedOn: () => this.waitedOn(entry),
      stretch,
      head,
      chunks: [],
      offsets: [],
      received: 0,
      inFlight: true,
      controller: new AbortController(),
      used: this.clock++,
      seek: this.seeks,
    };
    this.entries.splice(this.indexAfter(start), 0, entry);
    stretch.inFlight++;
    stretch.entries++;
    this.active++;
    if (stripe) this.stripesInFlight++;
    const signal = entry.controller.signal;
    const reading = readRange(
      this.transport,
      entry,
      signal,
      (chunk) => this.landed(entry, chunk),
      onResponse,
    );
    return reading.then(
      (whole) => {
        this.ended(entry, null);
        return whole;
      },
      (error: unknown) => {
        this.ended(entry, signal.aborted ? null : { error });
        throw error;
      },
    );
  }

  /** True while a read waits on bytes the range still owes. */
  private waitedOn(entry: Entry): boolean {
    const from = entry.start + entry.received;
    return [...this.demands].some((d) => d.position < entry.end && from < d.end);
  }

  private landed(entry: Entry, chunk: Uint8Array): void {
    entry.offsets.push(entry.start + entry.received);
    entry.chunks.push(chunk);
    entry.received += chunk.length;
    entry.used = this.clock++;
    this.held += chunk.length;
    if (this.disposed) return;
    for (const stretch of this.stretches) stretch.delivered = this.landedEnd(stretch.delivered);
    for (const demand of this.demands) this.feed(demand);
    this.evict();
    this.schedule();
  }

  /**
   * A range ended: complete, cut short by an abort or a whole-file answer, or failed. A failed
   * range stops its stretch's target at its first missing byte, so nothing plans those bytes again
   * until a read asks for them. It errors every stream waiting on its missing bytes, and every
   * stream waiting past them on bytes no current stretch will fetch. Received bytes stay in the
   * store.
   */
  private ended(entry: Entry, failure: { error: unknown } | null): void {
    const stretch = entry.stretch;
    entry.inFlight = false;
    entry.end = entry.start + entry.received;
    this.active--;
    if (entry.stripe) this.stripesInFlight--;
    // The browser may record a response a moment after its end, so every range asks again.
    else this.shared ||= sharesConnection(this.transport.planUrl);
    stretch.inFlight--;
    if (entry.received === 0) this.remove(entry);
    if (this.disposed) return;
    if (failure) {
      stretch.target = Math.min(stretch.target, entry.end);
      // A stream waiting at or past the failed range errors when no current stretch will fetch
      // its next missing byte; after a seek, another stretch may fetch what an old range failed
      // on. `wants()` plans only below a target, so a byte at one is not fetched.
      for (const demand of this.demands) {
        const gap = this.nextMissing(demand.position).start;
        if (demand.end <= entry.end || gap >= demand.end) continue;
        const other = this.stretches.find(
          (s) => s.seek === this.seeks && s.delivered <= gap && gap < s.target,
        );
        if (other) {
          // It takes the whole read over, not only the part below its own target.
          other.target = Math.max(other.target, demand.end);
          continue;
        }
        this.demands.delete(demand);
        demand.controller.error(failure.error);
      }
    }
    this.retireIfDone(stretch);
    this.evict();
    this.schedule();
  }

  private remove(entry: Entry): void {
    this.entries.splice(this.entries.indexOf(entry), 1);
    this.held -= entry.received;
    entry.stretch.entries--;
  }

  /**
   * A stretch with nothing in flight retires once it is old (a seek came after its latest read)
   * or once it holds no entry and nothing wants a range from it: no slot waits for it and no
   * waiting read needs its next byte. A tail short of a range, which only a later read plans, does
   * not keep it; that read starts a stretch of its own.
   */
  private retireIfDone(stretch: Stretch): void {
    if (stretch.retired || stretch.inFlight > 0) return;
    const old = stretch.seek !== this.seeks;
    if (!old && (stretch.entries > 0 || this.wants(stretch))) return;
    stretch.retired = true;
    this.stretches.splice(this.stretches.indexOf(stretch), 1);
    const queued = this.queue.indexOf(stretch);
    if (queued >= 0) this.queue.splice(queued, 1);
  }

  /**
   * Drops whole entries while the store is past its budget: first the entries the reads have
   * passed, least recently used first, then the read-ahead no read has reached, farthest first.
   *
   * Read-ahead lands long before a read reaches it, so by use alone it is the oldest entry once the
   * read-ahead passes half the store, and dropping it would fetch it again.
   */
  private evict(): void {
    if (this.held <= this.storeBytes) return;
    const candidates = this.entries
      .filter((entry) => !entry.inFlight && this.evictable(entry))
      .map((entry) => ({ entry, unread: this.unread(entry) }))
      .sort((a, b) => {
        if (a.unread !== b.unread) return a.unread ? 1 : -1;
        return a.unread ? b.entry.start - a.entry.start : a.entry.used - b.entry.used;
      })
      .map(({ entry }) => entry);
    for (const entry of candidates) {
      if (this.held <= this.storeBytes) break;
      this.remove(entry);
      this.retireIfDone(entry.stretch);
    }
  }

  /**
   * An entry ahead of its stretch's next missing byte and furthest read and below its target is
   * read-ahead its stretch will reach; an entry that overlaps the read-ahead past a read position,
   * from the position to `floorEnd` of it, is read-ahead its reader will reach; and an entry a
   * waiting stream still needs would have to be fetched again.
   *
   * After a seek the video pump starts at the keyframe before the position, up to a keyframe
   * interval behind the audio pump, and reads bytes the audio pump has passed. A stretch's `read`
   * is its furthest read, the audio pump's, so without the second protection those bytes count as
   * passed and go first, and the video pump fetches them again in a new stretch.
   *
   * The first two protections let the store hold more than `storeBytes`. The first adds the
   * read-ahead the current stretches have fetched and not yet delivered, at most 4 ranges each
   * (2 MiB each, 4 MiB for a warm head, 8 MiB for a steady one). The second adds the read-ahead past the two positions,
   * at most 32 MiB and 128 KiB each, and the entries that straddle its ends; it overlaps the first
   * where a position's stretch has not delivered its read-ahead yet. Evicting either instead would
   * drop bytes a reader is about to read, which would then be fetched again. An entry at or past a
   * target a failed range cut is not protected by the first: the stretch stops below it, so it
   * never reaches the entry.
   */
  private evictable(entry: Entry): boolean {
    const stretch = entry.stretch;
    if (!stretch.retired && ahead(entry) && entry.start < stretch.target) {
      return false;
    }
    for (const position of this.positions) {
      if (position < entry.end && entry.start < floorEnd(position, position)) return false;
    }
    for (const demand of this.demands) {
      if (demand.position < entry.end && entry.start < demand.end) return false;
    }
    return true;
  }

  /**
   * True for an entry between a current stretch's furthest read and its target, whichever stretch
   * fetched it: a stretch reads on through held bytes another stretch fetched.
   */
  private unread(entry: Entry): boolean {
    return this.stretches.some(
      (stretch) =>
        stretch.seek === this.seeks && entry.end > stretch.read && entry.start < stretch.target,
    );
  }

  /** Hands a stream every landed byte it is owed from its position on, and closes it when done. */
  private feed(demand: Demand): void {
    while (demand.position < demand.end) {
      const view = this.landedView(demand.position, demand.end);
      if (!view) break;
      demand.controller.enqueue(view);
      demand.position += view.length;
    }
    if (demand.position >= demand.end) {
      this.demands.delete(demand);
      demand.controller.close();
    }
  }

  /** The landed bytes from `position` to the end of their chunk, at most to `end`; no copy. */
  private landedView(position: number, end: number): Uint8Array | null {
    const entry = this.entries[this.indexAfter(position) - 1];
    if (!entry || position >= entry.start + entry.received) return null;
    entry.used = this.clock++;
    let low = 0;
    let high = entry.offsets.length - 1;
    while (low < high) {
      const mid = (low + high + 1) >> 1;
      if (entry.offsets[mid]! <= position) low = mid;
      else high = mid - 1;
    }
    const chunk = entry.chunks[low]!;
    const from = position - entry.offsets[low]!;
    return chunk.subarray(from, Math.min(chunk.length, from + end - position));
  }

  /** The index of the first entry that starts after `position`. */
  private indexAfter(position: number): number {
    let low = 0;
    let high = this.entries.length;
    while (low < high) {
      const mid = (low + high) >> 1;
      if (this.entries[mid]!.start <= position) low = mid + 1;
      else high = mid;
    }
    return low;
  }

  /**
   * The first byte at or after `position` that no entry holds or fetches, and the start of the
   * next entry after it (the gap's end), or the file's size.
   */
  private nextMissing(position: number): { start: number; end: number } {
    let index = this.indexAfter(position);
    const before = this.entries[index - 1];
    if (before && before.end > position) position = before.end;
    while (index < this.entries.length && this.entries[index]!.start <= position) {
      position = Math.max(position, this.entries[index]!.end);
      index++;
    }
    return {
      start: position,
      end: this.entries[index]?.start ?? this.size ?? Number.POSITIVE_INFINITY,
    };
  }

  /** The end of the landed bytes that run on without a gap from `position`. */
  private landedEnd(position: number): number {
    for (
      let index = Math.max(0, this.indexAfter(position) - 1);
      index < this.entries.length;
      index++
    ) {
      const entry = this.entries[index]!;
      if (entry.start > position) break;
      if (entry.end <= position) continue;
      const landed = entry.start + entry.received;
      if (landed <= position) break;
      position = landed;
      if (landed < entry.end) break;
    }
    return position;
  }
}
