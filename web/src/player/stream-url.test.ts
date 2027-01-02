import { afterEach, describe, expect, it } from "vitest";
import {
  buildPlayerStreamUrl,
  preconnectToStreamOrigin,
  resetPreconnectedOriginsForTests,
} from "./stream-url";

it.each([
  [
    "/api/v1",
    "/api/v2/stream/session?st=opaque%2Bsignature",
    "/api/v2/stream/session?st=opaque%2Bsignature&token=access",
  ],
  ["/api/v1", "/api/v1/stream/session?st=opaque", "/api/v2/stream/session?st=opaque&token=access"],
  [
    "https://silo.example.test/base/api/v1",
    "/api/v2/playback/transcode/session/master.m3u8?st=opaque",
    "https://silo.example.test/base/api/v2/playback/transcode/session/master.m3u8?st=opaque&token=access",
  ],
  ["/api/v1", "/stream/session", "/api/v2/stream/session?token=access"],
  // Absolute URLs name a proxy node that authorizes from the signed token in
  // the URL; the login token must never be sent there.
  [
    "/api/v1",
    "https://proxy.example.test/stream/transcode/opaque/master.m3u8",
    "https://proxy.example.test/stream/transcode/opaque/master.m3u8",
  ],
  [
    "https://silo.example.test/base/api/v1",
    "http://node.example.test:8097/stream/remux/opaque",
    "http://node.example.test:8097/stream/remux/opaque",
  ],
])("resolves server media paths from configured API base %s", (base, path, expected) => {
  expect(buildPlayerStreamUrl(base, path, "access")).toBe(expected);
});

it.each(["/api/v1", "/api/v2", "https://silo.example.test/base/api/v1"])(
  "projects realtime subtitle paths without changing signed query bytes from %s",
  (base) => {
    const root = base.replace(/\/api\/v[12]$/, "");
    expect(
      buildPlayerStreamUrl(base, "/stream/session/subtitles/4.vtt?st=a%2Bb&file_id=7", "access"),
    ).toBe(`${root}/api/v2/stream/session/subtitles/4.vtt?st=a%2Bb&file_id=7&token=access`);
    expect(buildPlayerStreamUrl(base, "/stream/session/subtitles/4/fonts?st=a%2Bb", null)).toBe(
      `${root}/api/v2/stream/session/subtitles/4/fonts?st=a%2Bb`,
    );
    expect(
      buildPlayerStreamUrl(base, "https://proxy.example.test/stream/opaque?st=a%2Bb", null),
    ).toBe("https://proxy.example.test/stream/opaque?st=a%2Bb");
  },
);

describe("preconnectToStreamOrigin", () => {
  afterEach(() => {
    resetPreconnectedOriginsForTests();
    for (const link of document.head.querySelectorAll('link[rel="preconnect"]')) {
      link.remove();
    }
  });

  it("injects one anonymous preconnect link per distinct origin and never duplicates existing tags", () => {
    const existing = document.createElement("link");
    existing.rel = "preconnect";
    existing.href = "https://existing-proxy.example.test/";
    document.head.appendChild(existing);

    preconnectToStreamOrigin("https://existing-proxy.example.test/stream/abc");
    preconnectToStreamOrigin("https://proxy-a.example.test/stream/1");
    preconnectToStreamOrigin("https://proxy-a.example.test/stream/2");
    preconnectToStreamOrigin("/api/v2/stream/relative");
    preconnectToStreamOrigin(`${window.location.origin}/api/v2/stream/same-origin`);

    const links = Array.from(
      document.head.querySelectorAll<HTMLLinkElement>('link[rel="preconnect"]'),
    );
    expect(links.map((link) => new URL(link.href).origin)).toEqual([
      "https://existing-proxy.example.test",
      "https://proxy-a.example.test",
    ]);
    expect(links[1]?.crossOrigin).toBe("anonymous");
  });
});
