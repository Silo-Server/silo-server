import { afterEach, describe, expect, it, vi } from "vitest";
import {
  createPlexPin,
  getPlexFallbackURLs,
  MAX_PLEX_FALLBACK_URLS,
  resolvePlexHomeUserServer,
  type BrowserPlexServer,
} from "./plexAuth";

function server(fields: Partial<BrowserPlexServer>): BrowserPlexServer {
  return {
    name: "Plex",
    clientIdentifier: "server-1",
    accessToken: "token",
    remoteURL: "",
    localURL: "",
    connectionURLs: [],
    owned: true,
    hasRemoteURL: false,
    hasLocalURL: false,
    ...fields,
  } as BrowserPlexServer;
}

describe("getPlexFallbackURLs", () => {
  it("puts HTTPS addresses ahead of cleartext ones before applying the limit", () => {
    const cleartext = Array.from({ length: 40 }, (_, i) => `http://192.168.1.${10 + i}:32400`);
    const fallbacks = getPlexFallbackURLs(
      server({
        remoteURL: "https://remote.plex.direct:32400",
        connectionURLs: [...cleartext, "https://relay.plex.direct:443"],
      }),
    );

    expect(fallbacks).toHaveLength(MAX_PLEX_FALLBACK_URLS);
    expect(fallbacks[0]).toBe("https://relay.plex.direct:443");
  });
});

// Answers plex.tv requests by method and path; anything unlisted is a 404.
function stubPlexTV(routes: Record<string, () => Response>) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string, init?: RequestInit) => {
      const route = `${init?.method ?? "GET"} ${new URL(input).pathname}`;
      return routes[route]?.() ?? new Response("not found", { status: 404 });
    }),
  );
}

const json =
  (body: unknown, status = 200) =>
  () =>
    Response.json(body, { status });

describe("Plex Home", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("refuses a server the Home user cannot reach", async () => {
    stubPlexTV({
      "POST /api/v2/home/users/kid/switch": json({ authToken: "kid-token" }),
      "GET /api/v2/resources": json([]),
    });
    const kid = { uuid: "kid", title: "Kid", protected: false, restricted: true };

    await expect(resolvePlexHomeUserServer("owner-token", kid, "", "srv")).rejects.toThrow(
      "Kid does not have access to this Plex server",
    );
  });
});

describe("plex.tv failures", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("reports the status, never the response body", async () => {
    stubPlexTV({
      "POST /api/v2/pins": () => new Response("<html>502 Bad Gateway</html>", { status: 502 }),
    });

    await expect(createPlexPin()).rejects.toThrow(/^Plex request failed with status 502$/);
  });
});
