/**
 * The bridge between the request boundary and the one dialog that asks for a
 * fresh code. A sensitive operation refused with `recent_second_factor_required`
 * waits here while the person enters a code; `v2()` then repeats it once. The
 * dialog registers itself, so this module and the request boundary carry no UI.
 */

/** Asks for a code. Resolves true once the server accepted one, false when the person closed it. */
export type FreshSecondFactorPrompt = (
  methods: readonly string[],
  signal: AbortSignal,
) => Promise<boolean>;

let prompt: FreshSecondFactorPrompt | null = null;
let asking: { answer: Promise<boolean>; waiting: number; close: AbortController } | null = null;

export function registerFreshSecondFactorPrompt(next: FreshSecondFactorPrompt): () => void {
  prompt = next;
  return () => {
    if (prompt === next) prompt = null;
  };
}

/**
 * Asks the person for a code, or joins the dialog that is already open.
 * Resolves false when nobody can be asked. A request whose own signal aborts
 * stops waiting, and the dialog closes when no request waits for it any more.
 */
export async function askForFreshSecondFactor(
  methods: readonly string[],
  signal?: AbortSignal,
): Promise<boolean> {
  if (!prompt || signal?.aborted) return false;
  if (!asking) {
    const close = new AbortController();
    const current = { answer: Promise.resolve(false), waiting: 0, close };
    current.answer = prompt(methods, close.signal)
      .catch(() => false)
      .finally(() => {
        if (asking === current) asking = null;
      });
    asking = current;
  }
  const current = asking;
  current.waiting += 1;
  let stop: (() => void) | undefined;
  const aborted = new Promise<boolean>((resolve) => {
    stop = () => resolve(false);
    signal?.addEventListener("abort", stop, { once: true });
  });
  try {
    return await Promise.race([current.answer, aborted]);
  } finally {
    if (stop) signal?.removeEventListener("abort", stop);
    current.waiting -= 1;
    if (current.waiting === 0) {
      // A dialog that is closing must not take in another request.
      if (asking === current) asking = null;
      current.close.abort();
    }
  }
}
