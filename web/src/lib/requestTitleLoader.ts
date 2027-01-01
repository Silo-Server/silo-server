import {
  queryRequestSystemTitles,
  REQUEST_TITLES_PER_CALL,
  type RequestSystemTitle,
  type RequestTitleRef,
} from "@/api/requestSystem";

/** How long a title waits for others to share its call. A page's cards all ask at once. */
const GATHER_MS = 10;

function titleKey(ref: RequestTitleRef): string {
  return `${ref.media_type}-${ref.tmdb_id}`;
}

interface Waiting {
  ref: RequestTitleRef;
  promise: Promise<RequestSystemTitle>;
  resolve: (title: RequestSystemTitle) => void;
  reject: (reason: unknown) => void;
}

let waiting = new Map<string, Waiting>();

async function send(batch: Waiting[]) {
  try {
    const titles = await queryRequestSystemTitles(batch.map((one) => one.ref));
    const byKey = new Map(titles.map((title) => [titleKey(title as RequestTitleRef), title]));
    for (const one of batch) {
      const title = byKey.get(titleKey(one.ref));
      if (title) one.resolve(title);
      else one.reject(new Error("the answer left a title out"));
    }
  } catch (error) {
    for (const one of batch) one.reject(error);
  }
}

function flush() {
  const all = [...waiting.values()];
  waiting = new Map();
  for (let start = 0; start < all.length; start += REQUEST_TITLES_PER_CALL) {
    void send(all.slice(start, start + REQUEST_TITLES_PER_CALL));
  }
}

/**
 * Reads one title's requests. Titles asked for at about the same time share a
 * call, so a page of cards sends one call per hundred titles and each card
 * keeps its own cache entry.
 */
export function loadRequestSystemTitle(ref: RequestTitleRef): Promise<RequestSystemTitle> {
  const key = titleKey(ref);
  const same = waiting.get(key);
  if (same) return same.promise;
  if (waiting.size === 0) setTimeout(flush, GATHER_MS);
  let resolve!: Waiting["resolve"];
  let reject!: Waiting["reject"];
  const promise = new Promise<RequestSystemTitle>((onResolve, onReject) => {
    resolve = onResolve;
    reject = onReject;
  });
  waiting.set(key, { ref, promise, resolve, reject });
  return promise;
}
