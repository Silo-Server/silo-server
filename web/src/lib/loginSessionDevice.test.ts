import { expect, it } from "vitest";
import { loginSessionDevice } from "./loginSessionDevice";

it("keeps the approved app name even when it resembles a browser", () => {
  const device_name = "Third-party · Silo Chrome/123 for Android";
  expect(loginSessionDevice({ device_name }).name).toBe(device_name);
});
