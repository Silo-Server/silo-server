import { describe, expect, it } from "vitest";

import { isOriginAddress, isWebAddress, localOrigin, publicOrigin, withScheme } from "./webAddress";

describe("withScheme", () => {
  it("adds https by default and http when asked, and trims trailing slashes", () => {
    expect(withScheme("silo.example.com/")).toBe("https://silo.example.com");
    expect(withScheme("192.168.1.20:8090/", "http")).toBe("http://192.168.1.20:8090");
    expect(withScheme("https://192.168.1.20:8443/", "http")).toBe("https://192.168.1.20:8443");
    expect(withScheme("   ")).toBe("");
  });
});

describe("isOriginAddress", () => {
  it("accepts plain http(s) origins and refuses paths, queries, fragments, or userinfo", () => {
    expect(isOriginAddress("http://192.168.1.20:8090")).toBe(true);
    expect(isOriginAddress("https://nas.local:8443/")).toBe(true);
    expect(isOriginAddress("http://[fd00::1]:8090")).toBe(true);
    expect(isOriginAddress("http://192.168.1.20:8090/silo")).toBe(false);
    expect(isOriginAddress("http://192.168.1.20:8090?x=1")).toBe(false);
    expect(isOriginAddress("http://192.168.1.20:8090?")).toBe(false);
    expect(isOriginAddress("http://192.168.1.20:8090#top")).toBe(false);
    expect(isOriginAddress("http://user@192.168.1.20:8090")).toBe(false);
    expect(isOriginAddress("192.168.1.20:8090")).toBe(false);
    expect(isWebAddress("https://silo.example.com/subpath")).toBe(true);
  });
});

describe("publicOrigin and localOrigin", () => {
  it("offers public HTTPS domains for public URL and never for local URL", () => {
    const loc = {
      protocol: "https:",
      hostname: "silo.example.com",
      origin: "https://silo.example.com",
    };
    expect(publicOrigin(loc)).toBe("https://silo.example.com");
    expect(localOrigin(loc)).toBeNull();
  });

  it("offers reachable LAN addresses for local URL and excludes loopback and public IPs", () => {
    const cases: Array<[string, string, string | null]> = [
      ["http:", "192.168.1.20", "http://192.168.1.20:8090"],
      ["http:", "10.0.0.5", "http://10.0.0.5:8090"],
      ["http:", "172.16.0.10", "http://172.16.0.10:8090"],
      ["http:", "172.31.255.1", "http://172.31.255.1:8090"],
      ["http:", "172.32.0.1", null],
      ["http:", "[fd12:3456::1]", "http://[fd12:3456::1]:8090"],
      ["http:", "nas.local", "http://nas.local:8090"],
      ["http:", "media.home.arpa", "http://media.home.arpa:8090"],
      ["http:", "homeserver", "http://homeserver:8090"],
      ["http:", "localhost", null],
      ["http:", "silo.localhost", null],
      ["http:", "127.0.0.1", null],
      ["http:", "[::1]", null],
      ["http:", "203.0.113.10", null],
    ];
    for (const [protocol, hostname, want] of cases) {
      const origin = `${protocol}//${hostname}:8090`;
      expect(localOrigin({ protocol, hostname, origin })).toBe(want);
    }
  });
});
