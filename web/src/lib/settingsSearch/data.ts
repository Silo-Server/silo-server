import { appIntl } from "@/i18n";
import { speculationAllowed } from "@/lib/intentPrefetch";

import type { SettingsSearchData } from "./search";
import wordVectorsUrl from "./wordVectors.bin?url";

/** The interface language whose words the vectors know; on another they add noise. */
export const VECTOR_LANGUAGE = "en";

let data: SettingsSearchData = {};
let loading: Promise<void> | undefined;
const listeners = new Set<() => void>();

function add(part: SettingsSearchData) {
  data = { ...data, ...part };
  for (const listener of listeners) listener();
}

async function loadWordVectors() {
  const [{ parseWordVectors }, response] = await Promise.all([
    import("./wordVectors"),
    fetch(wordVectorsUrl),
  ]);
  if (!response.ok) throw new Error(`Settings search vectors: HTTP ${response.status}`);
  add({ vectors: parseWordVectors(await response.arrayBuffer()) });
}

/**
 * Loads what makes settings search understand plain questions. Call it when
 * search opens, not with the page. Search already works on labels and keywords
 * while this loads, and carries on that way when a part fails; the next
 * opening tries that part again. The vectors are about 1 MB, so a connection
 * asked to save data does without them.
 */
export function loadSettingsSearchData(): void {
  const wantsVectors = appIntl().locale === VECTOR_LANGUAGE && speculationAllowed();
  loading ??= Promise.allSettled([
    !data.phrases &&
      import("./phrases").then((module) => add({ phrases: module.SETTINGS_SEARCH_PHRASES })),
    wantsVectors && !data.vectors && loadWordVectors(),
  ]).then(() => {
    loading = undefined;
  });
}

export function settingsSearchData(): SettingsSearchData {
  return data;
}

export function subscribeSettingsSearchData(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}
