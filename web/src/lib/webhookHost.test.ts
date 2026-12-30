import { expect, it } from "vitest";

import { webhookHostKind } from "@/lib/webhookHost";

it.each([
  ["localhost", "private"],
  ["10.1.2.3", "private"],
  ["100.64.0.1", "private"],
  ["100.128.0.1", "public"],
  ["172.31.0.1", "private"],
  ["172.32.0.1", "public"],
  ["192.168.1.10", "private"],
  ["198.18.0.1", "private"],
  ["8.8.8.8", "public"],
  ["::1", "private"],
  ["0:0:0:0:0:0:0:1", "private"],
  ["fd12:3456::1", "private"],
  ["fec0::1", "private"],
  ["64:ff9b::808:808", "private"],
  ["::ffff:192.168.1.10", "private"],
  ["::ffff:8.8.8.8", "public"],
  ["2606:4700:4700::1111", "public"],
  ["nas.local", "unknown"],
  ["10.example.com", "unknown"],
  ["fdroid.example.com", "unknown"],
] as const)("classifies %s as %s", (host, kind) => {
  expect(webhookHostKind(host)).toBe(kind);
});
