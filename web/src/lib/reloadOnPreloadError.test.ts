import { afterEach, describe, expect, it, vi } from "vitest";
import { installPreloadErrorReload } from "./reloadOnPreloadError";

function harness(now: () => number) {
  const reload = vi.fn();
  const storage = new Map<string, string>();
  return {
    reload,
    deps: {
      reload,
      now,
      getItem: (k: string) => storage.get(k) ?? null,
      setItem: (k: string, v: string) => storage.set(k, v),
    },
  };
}

/** Dispatches Vite's cancelable event, as its preload helper does. */
function failChunk() {
  const event = new Event("vite:preloadError", { cancelable: true });
  window.dispatchEvent(event);
  return event;
}

/**
 * A handler that decides not to reload leaves no state to wait on. The stubbed
 * probe settles within microtasks, so one macrotask turn lets the handler finish.
 */
async function letHandlerFinish() {
  await new Promise((resolve) => setTimeout(resolve, 0));
}

async function expectReloads(reload: ReturnType<typeof vi.fn>, times: number) {
  await vi.waitFor(() => expect(reload).toHaveBeenCalledTimes(times));
}

function stubServer(ok: boolean) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => {
      if (!ok) throw new TypeError("Failed to fetch");
      return new Response("<!doctype html>", { status: 200 });
    }),
  );
}

describe("installPreloadErrorReload", () => {
  let cleanups: Array<() => void> = [];

  afterEach(() => {
    cleanups.forEach((cleanup) => cleanup());
    cleanups = [];
    vi.unstubAllGlobals();
    vi.useRealTimers();
    document.head.querySelectorAll('link[rel="stylesheet"]').forEach((link) => link.remove());
  });

  it("does not reload again within the loop-guard window", async () => {
    let clock = 1_000_000;
    const { reload, deps } = harness(() => clock);
    stubServer(true);

    cleanups.push(installPreloadErrorReload(deps));
    failChunk();
    await expectReloads(reload, 1);

    // Post-reload page still hits the error seconds later: give up instead
    // of reload-looping.
    clock += 5_000;
    cleanups.push(installPreloadErrorReload(deps));
    failChunk();
    await letHandlerFinish();
    expect(reload).toHaveBeenCalledTimes(1);
    // Nothing would come of asking the server, so it isn't asked.
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it("reloads again once the guard window has passed (a later deploy)", async () => {
    let clock = 1_000_000;
    const { reload, deps } = harness(() => clock);
    stubServer(true);

    cleanups.push(installPreloadErrorReload(deps));
    failChunk();
    await expectReloads(reload, 1);

    clock += 10 * 60_000;
    cleanups.push(installPreloadErrorReload(deps));
    failChunk();
    await expectReloads(reload, 2);
  });

  it("leaves the page alone while the server cannot be reached, then reloads once it can", async () => {
    const { reload, deps } = harness(() => 1_000_000);
    cleanups.push(installPreloadErrorReload(deps));

    // Offline or restarting: a reload would land on the browser's error page.
    stubServer(false);
    const event = failChunk();
    await letHandlerFinish();
    expect(reload).not.toHaveBeenCalled();
    expect(event.defaultPrevented).toBe(false);

    // The unreachable attempt must not use up the loop guard.
    stubServer(true);
    failChunk();
    await expectReloads(reload, 1);
  });

  it("asks for the page without its query string", async () => {
    const { reload, deps } = harness(() => 1_000_000);
    stubServer(true);
    window.history.replaceState({}, "", "/settings/devices?code=one-time#section");
    cleanups.push(installPreloadErrorReload(deps));

    failChunk();
    await expectReloads(reload, 1);
    expect(fetch).toHaveBeenCalledWith(
      `${window.location.origin}/settings/devices`,
      expect.anything(),
    );
    window.history.replaceState({}, "", "/");
  });

  it("adds back a stylesheet that failed while the server could not be reached", async () => {
    vi.useFakeTimers();
    const { reload, deps } = harness(() => 1_000_000);
    stubServer(false);
    cleanups.push(installPreloadErrorReload(deps));

    // Vite never requests a stylesheet again once its preload failed, so a
    // route that loads later would render without it.
    const event = new Event("vite:preloadError", { cancelable: true });
    Object.assign(event, { payload: new Error("Unable to preload CSS for /assets/detail.css") });
    window.dispatchEvent(event);

    // The first retry waits a couple of seconds after the failed probe.
    await vi.advanceTimersByTimeAsync(5_000);
    expect(
      document.head.querySelector('link[rel="stylesheet"][href="/assets/detail.css"]'),
    ).not.toBeNull();
    expect(reload).not.toHaveBeenCalled();
  });
});

it("reports failed local bundles without the page URL, query, or unrelated resource names", () => {
  const entry = document.createElement("script");
  entry.type = "module";
  entry.src = "/assets/index-12345678.js";
  document.head.append(entry);
  const link = document.createElement("link");
  link.rel = "modulepreload";
  document.head.append(link);
  stubServer(true);
  const uninstall = installPreloadErrorReload(harness(() => 1_000_000).deps);
  try {
    window.history.replaceState({}, "", "/item/PRIVATE?code=PRIVATE");
    for (const href of [
      "https://example.invalid/assets/PRIVATE-abcdefgh.js",
      "/assets/PRIVATE.png",
      "/assets/SeriesContent-Abcd1234.js?code=PRIVATE",
    ]) {
      link.href = href;
      link.dispatchEvent(new Event("error"));
    }
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(fetch).toHaveBeenCalledWith(
      "/",
      expect.objectContaining({
        method: "HEAD",
        keepalive: true,
        referrerPolicy: "no-referrer",
        credentials: "omit",
        headers: {
          "X-Silo-Asset-Failure": "resource item index-12345678.js SeriesContent-Abcd1234.js 0",
        },
      }),
    );
    link.href = "/assets/LibraryPage-Abcd1234.js";
    for (let i = 0; i < 20; i++) link.dispatchEvent(new Event("error"));
    expect(fetch).toHaveBeenCalledWith(
      "/",
      expect.objectContaining({
        headers: {
          "X-Silo-Asset-Failure": "resource item index-12345678.js LibraryPage-Abcd1234.js 0",
        },
      }),
    );
    expect(vi.mocked(fetch).mock.calls.length).toBeLessThan(20);
    const event = new Event("vite:preloadError");
    Object.assign(event, {
      payload: new TypeError(
        "Failed to fetch dynamically imported module: /assets/ItemDetail-Abcd1234.js?code=PRIVATE",
      ),
    });
    window.dispatchEvent(event);
    expect(fetch).toHaveBeenCalledWith(
      "/",
      expect.objectContaining({
        headers: {
          "X-Silo-Asset-Failure": "preload item index-12345678.js ItemDetail-Abcd1234.js 0",
        },
      }),
    );
  } finally {
    uninstall();
    link.remove();
    entry.remove();
    window.history.replaceState({}, "", "/");
    vi.unstubAllGlobals();
  }
});
