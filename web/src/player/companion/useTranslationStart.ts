import { useCallback, useEffect, useRef } from "react";

import type { RecapSection } from "./useWatchCompanion";

interface TranslationStartOptions {
  /** The section as the read shows it; absent until the read answers. */
  section: Pick<RecapSection, "state" | "translation"> | undefined;
  /** Names the recap asked for: the attempt, the file and the recap. Null while no request can be sent. */
  key: string | null;
  /** Asks the server for the recap again, which starts its translation. */
  send: () => Promise<unknown>;
  /** Runs after the request is answered, so the read can show the new state. */
  onAnswered: () => void;
  /**
   * The player's record of requests sent, which outlives the panel and the
   * minimized player. Without it the record lasts as long as the caller.
   */
  claim?: (request: string) => boolean;
}

/** A record of requests sent: true the first time a request is named, false after. */
export function useRequestRecord(): (request: string) => boolean {
  const sent = useRef(new Set<string>());
  return useCallback((request) => {
    if (sent.current.has(request)) return false;
    sent.current.add(request);
    return true;
  }, []);
}

/**
 * Asks the server to translate a recap that is ready in another language than
 * the interface's: the read says so with `translation.state` `not_started`.
 * The request is the recap's own, sent again; the server starts one translation
 * per recap and language. It goes once per recap and language: a refusal is
 * final, and the recap shows as written.
 */
export function useTranslationStart({
  section,
  key,
  send,
  onAnswered,
  claim,
}: TranslationStartOptions) {
  const own = useRequestRecord();
  const first = claim ?? own;
  const translation = section?.state === "ready" ? section.translation : undefined;
  const wanted = translation?.state === "not_started";
  const language = translation?.language;

  useEffect(() => {
    if (key === null || !wanted) return;
    if (!first(`${key}:${language}`)) return;
    void send().then(onAnswered, () => {});
  }, [first, key, language, onAnswered, send, wanted]);
}
