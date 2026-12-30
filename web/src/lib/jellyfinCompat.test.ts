import { describe, expect, it } from "vitest";

import { isInvalidAddress, isServerOnlyAddress, suggestJellyfinAddress } from "./jellyfinCompat";

describe("isServerOnlyAddress", () => {
  it.each(["http://127.0.0.1:8096", "localhost:8096", "http://[::1]", "http://0.0.0.0:8096"])(
    "flags %s",
    (address) => expect(isServerOnlyAddress(address)).toBe(true),
  );
  it.each(["", "http://192.168.1.20:8096", "https://127.example.com"])("accepts %s", (address) =>
    expect(isServerOnlyAddress(address)).toBe(false),
  );
});

describe("suggestJellyfinAddress", () => {
  it.each([
    ["http://192.168.1.20:8080", ":8096", "http://192.168.1.20:8096"],
    ["http://[fd00::1]:8080", "0.0.0.0:9000", "http://[fd00::1]:9000"],
    // A proxy may serve Jellyfin apps on any name.
    ["https://silo.example.com", ":8096", undefined],
    ["http://localhost:8080", ":8096", undefined],
    ["", ":8096", undefined],
    ["http://192.168.1.20:8080", "127.0.0.1:8096", undefined],
    ["http://192.168.1.20:8080", "", undefined],
  ])("from %s and %s gives %s", (publicURL, listen, want) =>
    expect(suggestJellyfinAddress(publicURL, listen)).toBe(want),
  );
});

describe("isInvalidAddress", () => {
  it.each([
    "media.example.org:8096",
    "https://user@media.example.org",
    "https://media.example.org/?a=b",
  ])("flags %s", (address) => expect(isInvalidAddress(address)).toBe(true));
  it.each(["", "http://127.0.0.1:8096", "https://media.example.org/jellyfin"])(
    "accepts %s",
    (address) => expect(isInvalidAddress(address)).toBe(false),
  );
});
