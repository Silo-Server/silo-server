/**
 * Reads a file as closed HTTP ranges, several at a time, for Mediabunny's public `CustomSource`.
 *
 * One HTTP connection to a long, lossy link moves a fraction of what the link can carry. The
 * reader keeps up to 4 ranges in flight and a read-ahead of about 32 MiB past every read.
 * Mediabunny, with its own cache off and no prefetch, calls `read(start, end)` for exactly the
 * bytes it needs; the answer is the bytes when one stored chunk holds them, else a stream that
 * yields them in order as the ranges land. Nothing else crosses: the reader imports no Mediabunny
 * type, so a worker on the other side of a `MessagePort` could run it unchanged.
 *
 * A stretch is a run of bytes the reader fetches forward from one start, the unit the rules
 * apply to. A read no stretch covers starts one; a read inside a stretch raises its target to
 * `floorEnd`. Until the first seek, each new stretch's first range is the warm head, 16 MiB from
 * the plan's own URL, while the stripes warm their connections; every other range is 2 MiB. A
 * stretch plans a range only when 2 MiB are missing below its target, when held bytes or the
 * file's end close the gap below it, or when a waiting read needs the gap; so its read-ahead can
 * stop up to 2 MiB short of the target until the reads move it on. At
 * most 3 ranges use the stripe URL at once; a fourth goes to the plan's own URL, whose connection
 * is already open. While the first stretch's head is in flight and no second stretch has started,
 * the first stretch leaves one slot free, so the cue read finds it. A stretch holds at most 4 of
 * its own ranges that are in flight or landed ahead of a byte it still misses; bytes another
 * stretch fetched never count. When none of its ranges in flight was planned since the latest
 * seek, a read that waits on bytes no request covers lets it plan one more. Stretches waiting for
 * a slot are served in arrival order.
 *
 * The store keeps one entry per range, in file order, and evicts whole entries past the budget:
 * first the entries the reads have passed, least recently used first, then the read-ahead no read
 * has reached, farthest first. An entry in flight, an entry ahead of its stretch's next missing
 * byte and below its target, an entry within the read-ahead past one of the two latest read
 * positions, and an entry a waiting read still needs are never evicted. A read position is where
 * one sequential reader, such as one of the engine's packet pumps, reads next.
 *
 * `open()` sends the warm head and, when the stripe URL differs from the plan's own URL, a 1-byte
 * probe of it, before Mediabunny reads anything, and settles on the head's answer alone. A
 * whole-file `200` means the server ignores `Range`, and the caller reads the file with
 * Mediabunny's stock `UrlSource` instead. No request repeats the head's byte 0. Every range goes
 * to the plan's own URL until the probe answers a matching `206` with no HTTP/2 or HTTP/3 report;
 * only then do ranges use the stripe URL. An HTTP/2 or HTTP/3 answer means one connection carries
 * every request, so stripes gain nothing; a probe the stripe URL refuses, fails or leaves silent
 * keeps every range on the plan's own URL. When the server names the plan's own URL as the stripe
 * URL, as it does for a proxy node and for the page's own origin, there is one URL, no stripe
 * and no probe: every range goes to that URL.
 *
 * With two URLs the reader holds its read-ahead while the probe and the first stretch's warm head
 * are both in flight: a range planned then would share the plan URL's one connection with the
 * head and fill the stretch's slots before the stripe connections open. Only a range a waiting
 * read still needs starts during the hold. The probe settling in any way, or the head ending,
 * whichever is first, ends the hold and plans the read-ahead at once; a seek ends it too.
 *
 * At a seek (`seek()`), every stream handed out before it errors with `READ_CANCELLED`, which
 * rejects the reads Mediabunny holds; until `seek()` resolves, one macrotask later, every
 * `read()` throws it, so the reads Mediabunny restarts from its queue fail too. Old stretches stop
 * planning; their ranges run to their end and their bytes stay. A read made after the seek that
 * waits on bytes no request covers, with all 4 slots held, aborts one range planned before it, once
 * per read, one at a time; a read that overlaps one already charged shares its abort. The range
 * owes the most bytes of those no waiting read needs and does not start at byte 0. The slot goes
 * first to a stretch a read waits on. A stretch is current again once a read made after the seek
 * lands in it.
 */
import { chooseVictim } from "./rangeReclaim";
import {
  probeStripeUrl,
  readRange,
  type MeteredFetch,
  type RangeTransport,
  type RetryDelay,
  type TransportRange,
} from "./rangeRequest";

/**
 * The size of one range, and the least a stretch waits to have missing below its target before it
 * plans one. A range is cut at its stretch's target, the file's end and held bytes.
 */
const RANGE_BYTES = 2 * 2 ** 20;
/** The most ranges in flight across the reader, the warm head included. */
const MAX_RANGES_IN_FLIGHT = 4;
/**
 * The most ranges one stretch holds in flight or landed ahead of a byte it misses, unless none of
 * them was planned since the latest seek and a waiting read needs bytes no request covers.
 */
const MAX_RANGES_PER_STRETCH = 4;
/** The warm head: what each new stretch reads first from the plan's own URL until a seek. */
const WARM_HEAD_BYTES = 16 * 2 ** 20;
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
  /** The plan's own stream URL, which carries the warm head. */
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
  /** The furthest end of the reads made in it since the latest seek: the read-ahead starts there. */
  read: number;
  /** The seek count the stretch serves; it plans ranges only while that is the latest. */
  seek: number;
  /** True once its first range, the warm head while that is open, has been planned. */
  headed: boolean;
  inFlight: number;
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
  /** The open's stretch, whose warm head the reserve protects. */
  private first: Stretch | null = null;
  /** Stretches that want a range and wait for a slot, in arrival order. */
  private queue: Stretch[] = [];
  private readonly demands = new Set<Demand>();
  /**
   * Since the latest seek, where each sequential reader reads next: the furthest end of its
   * reads, the most recently moved first, at most `READ_POSITIONS`.
   */
  private positions: number[] = [];
  private active = 0;
  /** True from `reclaim()`'s abort until the slot it frees goes to a stretch a read waits on. */
  private reclaiming = false;
  private stripesInFlight = 0;
  private headOpen = true;
  /** True once the probe shows the stripe URL answers ranges over separate connections. */
  private stripes = false;
  /** True from `open()` with two URLs until the probe settles, the warm head ends or a seek. */
  private holdAhead = false;
  /** True until the first stretch's warm head range ends, a second stretch starts, or a seek. */
  private reserveOpen = true;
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
   * Sends the warm head and, with two URLs, the probe, and settles on the head's answer: `ranged`
   * on its `206`, `ignores-range` on a whole-file `200`, which disposes the reader. The probe runs
   * on and turns the stripes on when it answers; a silent one holds nothing up. Rejects when the
   * head's answer is neither, or its transport fails past `getRetryDelay`. With two URLs the
   * read-ahead waits for the probe or the head's end, whichever comes first.
   */
  open(): Promise<OpenResult> {
    const first = this.newStretch(0);
    first.target = WARM_HEAD_BYTES;
    first.headed = true;
    this.first = first;
    this.holdAhead = this.transport.twoOrigins;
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
      this.startRange(first, 0, WARM_HEAD_BYTES, true, () => {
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
        // Any outcome ends the hold; a usable probe has turned the stripes on for what it plans.
        void probeStripeUrl(this.transport, this.probeController.signal).then((usable) => {
          this.stripes = usable;
          this.holdAhead = false;
          this.schedule();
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
    this.askFor(start, end);
    const whole = this.landedView(start, end);
    if (whole && whole.length === end - start) return whole;
    let demand: Demand;
    return new ReadableStream<Uint8Array>({
      start: (controller) => {
        demand = { position: start, end, controller, charged: false };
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
   * Ends the warm head and the reserve, errors every stream handed out so far with
   * `READ_CANCELLED`, and stops the stretches from planning; their ranges keep running. Until the
   * promise resolves, one macrotask later, every `read()` throws `READ_CANCELLED`: those are the
   * old playback's reads, which Mediabunny restarts from its queue once the held ones reject. A
   * second seek before then starts a new barrier.
   */
  seek(): Promise<void> {
    const seek = ++this.seeks;
    this.headOpen = false;
    this.reserveOpen = false;
    this.holdAhead = false;
    this.barrier = true;
    this.positions = [];
    this.queue = [];
    for (const demand of this.demands) demand.controller.error(READ_CANCELLED);
    this.demands.clear();
    for (const stretch of [...this.stretches]) this.retireIfDone(stretch);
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
   * no stretch covers starts one.
   */
  private askFor(start: number, end: number): void {
    const size = this.size!;
    const missing = this.nextMissing(start).start;
    let stretch: Stretch | null = null;
    for (const candidate of this.stretches) {
      // A stretch covers the read from its start to its target, unless the read needs bytes
      // behind the stretch's next missing byte: those were evicted, and a new stretch fetches them.
      if (candidate.start > start || start > candidate.target || missing < candidate.delivered) {
        continue;
      }
      if (!stretch || candidate.start > stretch.start) stretch = candidate;
    }
    if (!stretch) stretch = this.newStretch(start);
    stretch.target = Math.max(stretch.target, Math.min(size, floorEnd(start, end)));
    // The reads before a seek were the old playback's.
    stretch.read = stretch.seek === this.seeks ? Math.max(stretch.read, end) : end;
    stretch.seek = this.seeks;
    this.moveReadPosition(start, end);
    for (const entry of this.entries) {
      if (entry.start < end && start < entry.end) entry.used = this.clock++;
    }
    // The reading stretch asks for a slot before the stretches it wakes, as a reading worker did.
    if (!this.queue.includes(stretch) && this.eligible(stretch)) this.queue.push(stretch);
    this.schedule();
  }

  /**
   * A read that starts within `JOIN_WINDOW_BYTES` of a read position continues that reader and
   * moves its position to the read's end; Mediabunny reads a cluster's header and then its body,
   * which starts a few bytes before the header's end. The nearest position wins. Any other read
   * starts a position, and the one moved least recently past `READ_POSITIONS` goes. A position
   * also goes once the read that moved another reaches the end of its read-ahead: its reader may
   * have moved on, as a lone reader that jumps ahead does, and its read-ahead would then stay for
   * good. After a seek a read that joins a position ends none: it continues one pump, and the
   * other pump's position stays until a read starts a third. A far position an earlier read made,
   * such as Mediabunny's read of the Cues at the file's end, ends no other: no reader moves on
   * from it, and it leaves with the second pump's first read.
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
    // After a seek the two pumps read apart; a read that continues one of them shows nothing about
    // the other, so only a read that starts a position can end one.
    if (this.seeks > 0 && nearest >= 0) return;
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
      entries: 0,
      retired: false,
    };
    this.stretches.push(stretch);
    if (this.stretches.length > 1) this.reserveOpen = false;
    return stretch;
  }

  /** Starts ranges while a slot is free and a stretch wants one, in arrival order. */
  private schedule(): void {
    if (this.disposed || this.size === null) return;
    for (const stretch of this.stretches) {
      if (!this.queue.includes(stretch) && this.eligible(stretch)) this.queue.push(stretch);
    }
    while (this.active < MAX_RANGES_IN_FLIGHT && this.queue.length > 0) {
      const stretch = this.takeNext();
      if (!this.eligible(stretch)) continue;
      this.startNext(stretch);
      if (this.eligible(stretch)) this.queue.push(stretch);
    }
    this.reclaim();
  }

  /** The next stretch to plan: the first in line, or, for a reclaimed slot, one a read waits on. */
  private takeNext(): Stretch {
    if (!this.reclaiming) return this.queue.shift()!;
    this.reclaiming = false;
    const waiting = this.queue.findIndex((s) => this.eligible(s) && this.needed(s, true));
    return this.queue.splice(Math.max(0, waiting), 1)[0]!;
  }

  /**
   * With every slot held and no abort on its way, aborts the range `chooseVictim` picks for a read
   * made after the latest seek. A read is charged once, however many ranges it needs.
   */
  private reclaim(): void {
    if (this.active < MAX_RANGES_IN_FLIGHT) this.reclaiming = false;
    if (this.active < MAX_RANGES_IN_FLIGHT || this.reclaiming) return;
    const pick = chooseVictim({
      seeks: this.seeks,
      stretches: this.stretches,
      entries: this.entries,
      demands: this.demands,
      nextMissing: (position) => this.nextMissing(position),
    });
    if (!pick) return;
    pick.read.charged = true;
    pick.victim.controller.abort();
    this.reclaiming = true;
  }

  /**
   * Whether the scheduler may plan the stretch's next range: it wants one, and with the hold on, a
   * waiting read needs it. `retireIfDone()` asks `wants()`, so a held stretch is not retired.
   */
  private eligible(stretch: Stretch): boolean {
    if (!this.wants(stretch)) return false;
    return !this.holdAhead || this.needed(stretch, true);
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

  private wants(stretch: Stretch): boolean {
    if (stretch.retired || stretch.seek !== this.seeks) return false;
    // Held back by the reserve, not by a full pool: the stretch takes no place in the queue, so
    // the stretch that arrives next takes the reserved slot at once.
    if (this.reserveOpen && stretch === this.first && this.active >= MAX_RANGES_IN_FLIGHT - 1) {
      return false;
    }
    if (this.own(stretch) >= MAX_RANGES_PER_STRETCH && !this.stuck(stretch)) return false;
    const gap = this.nextMissing(stretch.delivered);
    if (gap.start >= stretch.target) return false;
    // A whole range, a gap that held bytes or the file's end close below the target, or a byte a
    // waiting read needs. Otherwise each read that moves the target would plan a range its size.
    if (gap.end <= stretch.target || stretch.target - gap.start >= RANGE_BYTES) return true;
    return this.needed(stretch);
  }

  /**
   * True when a waiting read needs bytes no request covers and none of the stretch's ranges planned
   * since the latest seek is in flight. Its count can then be held up by ranges from before the
   * seek, which may never end, and by the ranges landed past them; one more range moves it on.
   */
  private stuck(stretch: Stretch): boolean {
    const moving = this.entries.some(
      (entry) => entry.stretch === stretch && entry.inFlight && entry.seek === this.seeks,
    );
    return !moving && this.needed(stretch, true);
  }

  /** The stretch's own ranges in flight or landed ahead of a byte it still misses. */
  private own(stretch: Stretch): number {
    let own = 0;
    for (const entry of this.entries) {
      if (entry.stretch === stretch && (entry.inFlight || entry.start >= stretch.delivered)) own++;
    }
    return own;
  }

  /** Starts the stretch's next range at its first missing byte. */
  private startNext(stretch: Stretch): void {
    const gap = this.nextMissing(stretch.delivered);
    const head = this.headOpen && !stretch.headed;
    stretch.headed = true;
    const end = Math.min(
      gap.start + (head ? WARM_HEAD_BYTES : RANGE_BYTES),
      gap.end,
      stretch.target,
    );
    void this.startRange(stretch, gap.start, end, head).catch(() => {});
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
      // A stretch a seek has moved on from serves no read until one lands in it again.
      serving: () => stretch.seek === this.seeks,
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
    const plannedEnd = entry.end;
    const stretch = entry.stretch;
    entry.inFlight = false;
    entry.end = entry.start + entry.received;
    this.active--;
    if (entry.stripe) this.stripesInFlight--;
    stretch.inFlight--;
    // The first stretch's head is the first head range; a later one only finds the reserve over.
    if (entry.head) this.reserveOpen = false;
    if (entry.head && stretch === this.first) this.holdAhead = false;
    if (entry.received === 0) this.remove(entry);
    if (this.disposed) return;
    if (failure) {
      stretch.target = Math.min(stretch.target, entry.end);
      for (const demand of this.demands) {
        if (demand.position < plannedEnd && entry.end < demand.end) {
          this.demands.delete(demand);
          demand.controller.error(failure.error);
        }
      }
      // A stream waiting past the failed range errors too when no current stretch will fetch its
      // next missing byte. `wants()` plans only below a target, so a byte at one is not fetched.
      for (const demand of this.demands) {
        const gap = this.nextMissing(demand.position).start;
        if (demand.end <= entry.end || gap >= demand.end) continue;
        const fetched = this.stretches.some(
          (s) => s.seek === this.seeks && s.delivered <= gap && gap < s.target,
        );
        if (fetched) continue;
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
   * An entry ahead of its stretch's next missing byte and below its target is read-ahead its
   * stretch will reach; an entry that overlaps the read-ahead past a read position, from the
   * position to `floorEnd` of it, is read-ahead its reader will reach; and an entry a waiting
   * stream still needs would have to be fetched again.
   *
   * After a seek the video pump starts at the keyframe before the position, up to a keyframe
   * interval behind the audio pump, and reads bytes the audio pump has passed. A stretch's `read`
   * is its furthest read, the audio pump's, so without the second protection those bytes count as
   * passed and go first, and the video pump fetches them again in a new stretch.
   *
   * The first two protections let the store hold more than `storeBytes`. The first adds the
   * read-ahead the current stretches have fetched and not yet delivered, at most 4 ranges each
   * (2 MiB each, 16 MiB for a warm head). The second adds the read-ahead past the two positions,
   * at most 32 MiB and 128 KiB each, and the entries that straddle its ends; it overlaps the first
   * where a position's stretch has not delivered its read-ahead yet. Evicting either instead would
   * drop bytes a reader is about to read, which would then be fetched again. An entry at or past a
   * target a failed range cut is not protected by the first: the stretch stops below it, so it
   * never reaches the entry.
   */
  private evictable(entry: Entry): boolean {
    const stretch = entry.stretch;
    if (!stretch.retired && entry.start >= stretch.delivered && entry.start < stretch.target) {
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
