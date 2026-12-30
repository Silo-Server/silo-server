// @vitest-environment node

import { describe, expect, it } from "vitest";
import {
  buildDeviceDeepLink,
  buildInviteDeepLink,
  buildPinDeepLink,
  buildWatchPartyDeepLink,
} from "./appDeepLink";

describe("buildInviteDeepLink", () => {
  it("emits the silo://invite contract the Android app registers", () => {
    expect(buildInviteDeepLink("https://silo.example.test", "wIAUTS99-abc")).toBe(
      "silo://invite?server=https%3A%2F%2Fsilo.example.test&token=wIAUTS99-abc",
    );
  });

  it("rejects unrepresentable origins", () => {
    expect(buildInviteDeepLink("not a url", "t")).toBeNull();
    expect(buildInviteDeepLink("ftp://silo.example.net", "t")).toBeNull();
    expect(buildInviteDeepLink("https://user:pw@silo.example.net", "t")).toBeNull();
  });
});

describe("buildWatchPartyDeepLink", () => {
  it("emits the silo://watch-party contract the Apple app registers", () => {
    expect(buildWatchPartyDeepLink("https://silo.example.net:8443", "a+b/c=")).toBe(
      "silo://watch-party?server=https%3A%2F%2Fsilo.example.net%3A8443&token=a%2Bb%2Fc%3D",
    );
  });
});

describe("buildDeviceDeepLink", () => {
  it("emits the silo://device contract both apps register", () => {
    expect(buildDeviceDeepLink("3f2a9d5e", "https://silo.example.net:8443", "4821-7730")).toBe(
      "silo://device?server=3f2a9d5e&url=https%3A%2F%2Fsilo.example.net%3A8443&code=48217730",
    );
  });
});

describe("buildPinDeepLink", () => {
  it("emits the silo://pin contract with the code unchanged", () => {
    expect(buildPinDeepLink("3f2a9d5e", "https://silo.example.net:8443", "aB-3_x")).toBe(
      "silo://pin?server=3f2a9d5e&url=https%3A%2F%2Fsilo.example.net%3A8443&code=aB-3_x",
    );
  });
});
