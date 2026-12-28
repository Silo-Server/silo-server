import { useCallback, useLayoutEffect, useRef, useState } from "react";

type SavePatch<T> = (patch: Partial<T>, next: T) => Promise<T>;

interface Machine<T> {
  /** Shares this machine with a later editor for the same value while it saves. */
  key: string | undefined;
  /** The value the server last acknowledged. */
  confirmed: T;
  /** Patch whose save is in flight. */
  sending: Partial<T> | null;
  /** Edits not sent yet, merged, with the save to send them. */
  queued: Partial<T> | null;
  queuedSave: SavePatch<T> | null;
  /** Holds the queued edits back until steps that follow each other quickly end. */
  timer: ReturnType<typeof setTimeout> | undefined;
  /** Shows the machine's state in the editor mounted on it, if any. */
  publish: ((m: Machine<T>) => void) | null;
  /** A clear of the stored value waiting for the request in flight (clear). */
  queuedClear: (() => Promise<void>) | null;
}

/**
 * Keyed machines with a save in flight. An editor closed mid-save leaves its
 * save running; one reopened on the same key joins it instead of starting from
 * a stored copy the save hasn't reached yet and racing it with a second queue.
 */
const inFlight = new Map<string, unknown>();

/** Runs one request; when it settles, runs whatever queued up meanwhile. */
function run<T>(m: Machine<T>, sending: Partial<T>, request: () => Promise<void>) {
  m.sending = sending;
  if (m.key !== undefined) inFlight.set(m.key, m);
  void request().finally(() => {
    m.sending = null;
    const { queuedClear } = m;
    // A clear goes first: it was asked for before any edit still queued.
    if (queuedClear) {
      m.queuedClear = null;
      run(m, {}, queuedClear);
    } else if (m.queued && m.timer === undefined) {
      sendQueued(m);
    } else if (m.key !== undefined && inFlight.get(m.key) === m) {
      inFlight.delete(m.key);
    }
    m.publish?.(m);
  });
}

/** Send one patch, built on the last acknowledged value. */
function send<T>(m: Machine<T>, patch: Partial<T>, save: SavePatch<T>) {
  const next = { ...m.confirmed, ...patch };
  run(m, patch, () =>
    save(patch, next).then(
      (confirmed) => {
        m.confirmed = confirmed;
      },
      () => undefined,
    ),
  );
}

/** Sends the queued edits now, or behind the request in flight. */
function sendQueued<T>(m: Machine<T>) {
  clearTimeout(m.timer);
  m.timer = undefined;
  const { queued, queuedSave } = m;
  if (m.sending || !queued || !queuedSave) return;
  m.queued = null;
  m.queuedSave = null;
  send(m, queued, queuedSave);
}

function dropQueued<T>(m: Machine<T>) {
  clearTimeout(m.timer);
  m.timer = undefined;
  m.queued = null;
  m.queuedSave = null;
}

const viewOf = <T>(m: Machine<T>) => ({
  value: { ...m.confirmed, ...m.sending, ...m.queued } as T,
  saving: m.sending !== null || m.queued !== null,
});

/**
 * Local draft for an editor that saves every change as it is made (a panel
 * with no Save button), so the draft never claims a value the server didn't
 * store.
 *
 * Each edit shows at once. Saves go out one at a time: edits made while one is
 * in flight merge into a single queued patch. Every request is built when it
 * is sent, from the last acknowledged value plus that patch, so a rejected edit
 * is dropped instead of riding along in the next save, and two requests never
 * race at the server. An edit given a delay waits that long for the next one
 * first; `flush` sends it at once. A failed save puts its fields back to the last
 * acknowledged value without undoing newer edits; callers report the failure
 * themselves (the save function may toast and rethrow).
 *
 * Unmounting drops edits that haven't been sent, so nothing goes out after
 * the editor is gone (where a reset or a reopened editor couldn't stop it);
 * a save already in flight still completes. With `sendQueuedOnUnmount` they go
 * out behind that save instead, for an editor with controls pressed faster than
 * saves settle; it needs a `key`, so a reopened editor still joins them. Reset
 * the stored value through `clear`, which orders the reset after that save.
 *
 * With a `key` naming the stored value, an editor opened while an earlier
 * one's save for that key is still in flight starts from that save, not from
 * `initial`, and queues behind it. The caller's save should settle only once
 * the copy `initial` is read from shows the saved value.
 */
export function useAutosavedDraft<T extends object>(
  initial: T,
  key?: string,
  { sendQueuedOnUnmount = false }: { sendQueuedOnUnmount?: boolean } = {},
) {
  const [joined] = useState<Machine<T>>(
    () =>
      (key !== undefined ? (inFlight.get(key) as Machine<T> | undefined) : undefined) ?? {
        key,
        confirmed: initial,
        sending: null,
        queued: null,
        queuedSave: null,
        timer: undefined,
        publish: null,
        queuedClear: null,
      },
  );
  const machine = useRef(joined);
  const [view, setView] = useState(() => viewOf(joined));

  const publish = useCallback((m: Machine<T>) => setView(viewOf(m)), []);

  // Layout cleanup runs inside the commit that removes the editor, so a save
  // settling before passive effects flush (a transition unmount) can't start
  // the queued one.
  useLayoutEffect(() => {
    const m = machine.current;
    m.publish = publish;
    return () => {
      if (m.publish !== publish) return;
      m.publish = null;
      if (sendQueuedOnUnmount && m.key !== undefined) sendQueued(m);
      else dropQueued(m);
    };
  }, [publish, sendQueuedOnUnmount]);

  /** Save only the edited fields and confirm the value the caller resolved. */
  const editPatch = useCallback(
    (patch: Partial<T>, save: SavePatch<T>, delayMs = 0) => {
      const m = machine.current;
      m.queued = { ...m.queued, ...patch };
      m.queuedSave = save;
      clearTimeout(m.timer);
      if (delayMs > 0) m.timer = setTimeout(() => sendQueued(m), delayMs);
      else sendQueued(m);
      publish(m);
    },
    [publish],
  );

  const edit = useCallback(
    (patch: Partial<T>, save: (next: T) => Promise<unknown>, delayMs?: number) =>
      editPatch(
        patch,
        async (_patch, next) => {
          await save(next);
          return next;
        },
        delayMs,
      ),
    [editPatch],
  );

  const flush = useCallback(() => sendQueued(machine.current), []);

  /** Start from a freshly read server value; pending edits stay on top of it. */
  const reset = useCallback(
    (value: T) => {
      const m = machine.current;
      m.confirmed = value;
      publish(m);
    },
    [publish],
  );

  /**
   * Drop edits not sent yet, for when the stored value is about to be cleared:
   * a queued save would otherwise land after the clear and write it back.
   */
  const discardQueued = useCallback(() => {
    const m = machine.current;
    dropQueued(m);
    publish(m);
  }, [publish]);

  /**
   * Clears the stored value through `request` (a reset), in order with the
   * saves: edits not sent yet are dropped, the clear goes out once a save
   * already sent has settled (so that save can't land after it and write the
   * value back), and edits made after it wait for it and then build on
   * `cleared()`, read once the clear has succeeded: the value in effect with
   * nothing stored here, such as one inherited from a wider scope. If the
   * clear fails, edits made after it are dropped, unless a later clear is
   * waiting: those edits then wait for that one. The clear outlives the
   * editor: the value stays in flight under its key until the clear settles,
   * so an editor reopened meanwhile queues behind it.
   *
   * A field named in `keep` is stored apart from what is cleared: an edit to it
   * not sent yet still goes out, after the clear.
   */
  const clear = useCallback(
    (
      request: () => Promise<unknown>,
      cleared: (confirmed: T) => T,
      { keep }: { keep?: keyof T } = {},
    ) => {
      const m = machine.current;
      const { queued, queuedSave } = m;
      dropQueued(m);
      if (keep !== undefined && queued && keep in queued) {
        m.queued = { [keep]: queued[keep] } as Partial<T>;
        m.queuedSave = queuedSave;
      }
      const op = () =>
        request().then(
          () => {
            m.confirmed = cleared(m.confirmed);
          },
          () => {
            // The stored value is unknown after a failed clear, so edits
            // queued behind it don't go out built on a guess. Edits made
            // after a later reset belong to that reset and wait for it.
            if (m.queuedClear) return;
            dropQueued(m);
          },
        );
      if (m.sending) m.queuedClear = op;
      else run(m, {}, op);
      publish(m);
    },
    [publish],
  );

  return {
    value: view.value,
    saving: view.saving,
    edit,
    editPatch,
    flush,
    reset,
    discardQueued,
    clear,
  };
}
