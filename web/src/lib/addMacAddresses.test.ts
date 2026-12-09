import { describe, expect, it } from "vitest";

import { defaultServerAddress, isPrivateHost, pinFor } from "@/lib/addMacAddresses";
import type { NodePairingConnections } from "@/hooks/queries/admin/nodePairings";

const connections = {
  endpoints: [
    {
      kind: "provider",
      provider: "tailscale",
      display_name: "Tailscale",
      state: "connected",
      url: "https://silo.tail1234.ts.net",
    },
  ],
  local_route: { spki_sha256: "pin=", url: "http://192.168.1.20:8090" },
} as unknown as NodePairingConnections;

// The pin only matches the API listener's own key: sending it with an address
// that reaches a reverse proxy or the Tailscale plugin makes the Mac refuse
// that server's certificate, and the pairing can never finish.
describe("Add a Mac addresses", () => {
  it("pins direct addresses only", () => {
    expect(pinFor(new URL("http://192.168.1.20:8090"), "local", connections)).toBe("pin=");
    expect(pinFor(new URL("http://10.0.0.5:8090"), "local", connections)).toBe("pin=");
    expect(pinFor(new URL("https://192.168.1.20:8090"), "local", connections)).toBe("pin=");
    expect(pinFor(new URL("https://192.168.1.20"), "local", connections)).toBeUndefined();
    expect(pinFor(new URL("https://silo.example.com"), "local", connections)).toBeUndefined();
    expect(
      pinFor(new URL("https://silo.tail1234.ts.net"), "tailscale", connections),
    ).toBeUndefined();
  });

  // A custom address is usually a reverse proxy: pinning a plain http proxy
  // would make the Mac speak TLS to it.
  it("pins a custom address only when it is the local address", () => {
    expect(pinFor(new URL("http://192.168.1.20:8090"), "custom", connections)).toBe("pin=");
    expect(pinFor(new URL("http://proxy.home.example"), "custom", connections)).toBeUndefined();
    expect(pinFor(new URL("http://192.168.1.20"), "custom", connections)).toBeUndefined();
  });

  it("starts from the address each connection needs", () => {
    expect(defaultServerAddress("local", connections, "https://silo.example.com")).toBe(
      "http://192.168.1.20:8090",
    );
    expect(defaultServerAddress("tailscale", connections, "http://192.168.1.20:8090")).toBe(
      "https://silo.tail1234.ts.net",
    );
    expect(defaultServerAddress("local", undefined, "https://silo.example.com")).toBe("");
    expect(defaultServerAddress("local", undefined, "http://192.168.1.20:8090")).toBe(
      "http://192.168.1.20:8090",
    );
  });

  it("tells private hosts from public ones", () => {
    for (const host of [
      "192.168.1.2",
      "10.1.2.3",
      "172.20.0.1",
      "100.101.102.103",
      "mac.local",
      "silo.tail1.ts.net",
      "[fd00::1]",
    ]) {
      expect(isPrivateHost(host)).toBe(true);
    }
    for (const host of [
      "8.8.8.8",
      "172.32.0.1",
      "100.128.0.1",
      "silo.example.com",
      "fdroid.example.com",
    ]) {
      expect(isPrivateHost(host)).toBe(false);
    }
  });
});
