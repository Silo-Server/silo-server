import { expect, it } from "vitest";

import { pollSource } from "@/test/autoscanServer";

import { sourceHealth } from "./sourceDisplay";
import { autoscanWebhookURL, webhookAddressWarning } from "./webhookURL";

it("reports Autoscan being off over a source's last result, but not over its own switch", () => {
  const source = pollSource({ enabled: true, last_run_at: "2026-01-01T00:00:00Z" });
  expect(sourceHealth(source, false).kind).toBe("ok");
  expect(sourceHealth(source, true).kind).toBe("autoscan-off");
  expect(sourceHealth({ ...source, enabled: false }, true).kind).toBe("off");
});

it("warns about a webhook link on localhost or on the browser's own address", () => {
  const path = "/api/v2/autoscan/webhooks/tok";
  const localhost = "web.admin.autoscan.webhook.address.localhost";
  const lan = "http://silo.example:8080";
  expect(webhookAddressWarning(path, lan)).toBe("web.admin.autoscan.webhook.address.browser");
  expect(webhookAddressWarning(path, "http://localhost:8080")).toBe(localhost);
  expect(webhookAddressWarning("http://localhost." + path, lan)).toBe(localhost);
  // A configured address is trusted unless it is itself localhost.
  expect(webhookAddressWarning("https://127.media.example.org" + path, lan)).toBeNull();
  expect(webhookAddressWarning(lan + path, "http://localhost:8080")).toBeNull();
  expect(webhookAddressWarning("http://127.0.0.1:8080" + path, lan)).toBe(localhost);
});

it("uses the browser address and warns when the configured port is out of range", () => {
  const path = "/api/v2/autoscan/webhooks/tok";
  const origin = "https://silo.example";
  const invalid = "http://silo.example:99999" + path;
  expect(autoscanWebhookURL(invalid, origin)).toBe(origin + path);
  expect(webhookAddressWarning(invalid, origin)).toBe("web.admin.autoscan.webhook.address.browser");
});
