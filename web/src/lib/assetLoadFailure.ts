// Safari's import exception may omit the filename. The failing modulepreload
// link can identify the file even when Resource Timing has no HTTP status.
const ASSET = /^\/assets\/([A-Za-z0-9_][A-Za-z0-9._-]{0,95}-[A-Za-z0-9_-]{8}\.(?:js|css))$/;
const ENTRY = /^\/assets\/(index-[A-Za-z0-9_-]{8}\.js)$/;

function bundleName(href: string, pattern: RegExp): string | undefined {
  const url = new URL(href, location.origin);
  if (url.origin === location.origin) return pattern.exec(url.pathname)?.[1];
  return undefined;
}

type Stage = "resource" | "preload" | "guarded" | "boundary";

// A burst of link failures should still leave room for the reload decision
// and for the error screen, which can arrive after all those links fail.
const remaining: Record<Stage, number> = { resource: 6, preload: 2, guarded: 2, boundary: 2 };

export function reportAssetFailure(stage: Stage, href?: string) {
  if (!remaining[stage]) return;
  try {
    const script = document.querySelector<HTMLScriptElement>('script[type="module"][src]');
    const entry = script && bundleName(script.src, ENTRY);
    if (!entry) return;
    const asset = href && bundleName(href, ASSET);
    if (stage === "resource" && !asset) return;
    const page =
      location.pathname === "/"
        ? "home"
        : (/^\/(library|item)\//.exec(location.pathname)?.[1] ?? "other");
    const timing =
      asset && href
        ? (performance
            .getEntriesByName?.(new URL(href, location.origin).href, "resource")
            .at(-1) as PerformanceResourceTiming | undefined)
        : undefined;
    const status = timing?.responseStatus || 0;
    remaining[stage]--;
    // Report against the shell so a blocked asset URL cannot also block its
    // own report. Send only the build filenames and fixed categories.
    void fetch("/", {
      method: "HEAD",
      cache: "no-store",
      credentials: "omit",
      referrerPolicy: "no-referrer",
      redirect: "error",
      keepalive: true,
      headers: {
        "X-Silo-Asset-Failure": `${stage} ${page} ${entry} ${asset || "unknown"} ${status}`,
      },
    }).catch(() => {});
  } catch {
    // Diagnostics must never interrupt the original error or its recovery.
  }
}

export function onAssetError({ target }: Event) {
  if (
    target instanceof HTMLLinkElement &&
    (target.rel === "modulepreload" || target.rel === "stylesheet")
  ) {
    reportAssetFailure("resource", target.href);
  } else if (target instanceof HTMLScriptElement && target.src) {
    reportAssetFailure("resource", target.src);
  }
}
