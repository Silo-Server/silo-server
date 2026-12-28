import { useRef, useState } from "react";

import { isTvEditConflict, tvFieldErrors, type Guarded } from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { useT } from "@/i18n";

/**
 * One record being edited under its validator. A write that answers 412 marks
 * a conflict instead of failing: the admin's inputs live in the caller's own
 * state and stay on screen, and only `reload` swaps in the latest record and
 * its validator. Nothing else may be written until then. A refusal that names
 * fields hands them back in `fieldErrors`, keyed as `tvFieldErrors` keys them.
 */
export function useGuardedEditor<T, Unsaved extends null = never>(
  /** The record. With `Unsaved` null, none yet: the first write creates it. */
  initial: Guarded<T> | NoInfer<Unsaved>,
  read: (current: Guarded<T>) => Promise<Guarded<T>>,
) {
  type Write = (current: Guarded<T> | Unsaved) => Promise<Guarded<T> | void>;
  const t = useT();
  const [editor, setEditor] = useState<Guarded<T> | Unsaved>(initial);
  const [conflict, setConflict] = useState(false);
  const [error, setError] = useState("");
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const [saveFailed, setSaveFailed] = useState(false);
  // One write or reload at a time.
  const action = useSingleFlight();
  const readableError = (err: unknown) =>
    readableErrorText(err, t("web.admin.tv.common.actionFailed"));

  /** Forgets the last failure: what it was about is discarded, or tried again. */
  function clearError() {
    setError("");
    setFieldErrors({});
    setSaveFailed(false);
  }

  async function attempt(write: Write, ofEdits: boolean, errorText: (err: unknown) => string) {
    if (conflict) return false;
    const landed = await action.run(async () => {
      clearError();
      try {
        const next = await write(editor);
        if (next) setEditor(next);
        return true;
      } catch (err) {
        if (isTvEditConflict(err)) setConflict(true);
        else {
          setError(errorText(err));
          setFieldErrors(tvFieldErrors(err));
          setSaveFailed(ofEdits);
        }
        return false;
      }
    });
    return landed ?? false;
  }

  /** Runs one write; resolves true when it landed. */
  const run = (write: Write) => attempt(write, false, readableError);

  /**
   * Runs the write of the form's edits, whose failure is `saveFailed`.
   * `errorText` puts a refusal in words.
   */
  const runSave = (write: Write, errorText = readableError) => attempt(write, true, errorText);

  /**
   * Swaps in the latest record. Resolves the record the inputs were based on
   * and the one just read, for the caller to carry its inputs over (see
   * `rebase`), or null when the read failed and nothing changed.
   */
  async function reload(): Promise<{ previous: T; latest: T } | null> {
    if (!editor) return null;
    // Busy like a write: the caller rebases the inputs it holds now, so they
    // stay off until the answer is in.
    const moved = await action.run(async () => {
      try {
        const latest = await read(editor);
        setEditor(latest);
        setConflict(false);
        clearError();
        return { previous: editor.value, latest: latest.value };
      } catch (err) {
        setError(readableError(err));
        setSaveFailed(false);
        return null;
      }
    });
    return moved ?? null;
  }

  /** Marks the conflict a write outside `run` met, such as a delete that answered 412. */
  const markConflict = () => setConflict(true);

  /**
   * Forgets the refusal of a field once the admin edits it: one key, or every
   * key a control answers for. The refusal's summary goes with the last of
   * them: it was only ever shown through its fields, and must not appear by
   * itself once they are dealt with. A failure that named no field has no
   * field to clear, so it stays.
   */
  function clearFieldError(field: string | RegExp) {
    const kept = Object.entries(fieldErrors).filter(([key]) =>
      typeof field === "string" ? key !== field : !field.test(key),
    );
    if (kept.length === Object.keys(fieldErrors).length) return;
    setFieldErrors(Object.fromEntries(kept));
    if (kept.length === 0) setError("");
  }

  return {
    editor,
    /** Takes the record a write answered before a later write of the same save failed. */
    adopt: setEditor,
    conflict,
    markConflict,
    error,
    fieldErrors,
    /**
     * Whether the failure shown is a save's. It is about the edits, so the
     * page clears it once none is left; any other failure stays.
     */
    saveFailed,
    clearError,
    clearFieldError,
    busy: action.pending,
    run,
    runSave,
    reload,
  };
}

/** What a reload did to a form: its inputs afterwards, and which of them moved or stayed. */
export interface Rebase<D> {
  next: D;
  /** Fields the admin left alone that now show a different, reloaded value. */
  updated: (keyof D)[];
  /** Fields that still hold the admin's unsaved edit. */
  kept: (keyof D)[];
  /** The kept fields the other writer changed too: saving replaces their value. */
  overwrites: (keyof D)[];
}

const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

/**
 * A form's inputs after a reload, field by field: every field the admin
 * changed keeps what they entered, and every field they left alone takes the
 * reloaded record's value, so saving does not undo the other admin's edit to
 * it. `previous` is the record the inputs were based on.
 */
export function rebase<D extends object>(draft: D, previous: D, latest: D): Rebase<D> {
  const out: Rebase<D> = { next: { ...draft }, updated: [], kept: [], overwrites: [] };
  for (const key of Object.keys(draft) as (keyof D)[]) {
    const moved = !same(previous[key], latest[key]);
    if (same(draft[key], previous[key])) {
      out.next[key] = latest[key];
      if (moved) out.updated.push(key);
    } else if (!same(draft[key], latest[key])) {
      out.kept.push(key);
      if (moved) out.overwrites.push(key);
    }
  }
  return out;
}

/**
 * Runs one action at a time: a second call while the first is still running
 * does nothing, even within the same tick, where a `pending` state has not
 * re-rendered yet. `running` reads the same fact synchronously, for a dialog
 * that must not close while its action runs.
 */
export function useSingleFlight() {
  const running = useRef(false);
  const [pending, setPending] = useState(false);
  async function run<T>(action: () => Promise<T>) {
    if (running.current) return;
    running.current = true;
    setPending(true);
    try {
      return await action();
    } finally {
      running.current = false;
      setPending(false);
    }
  }
  return { pending, running, run };
}
