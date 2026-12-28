// @vitest-environment node

import { describe, expect, it } from "vitest";
import { canEditMarkers, isActingAdmin } from "./permissions";

describe("permissions", () => {
  it("rejects admins on a non-primary profile without the assigned permission", () => {
    expect(canEditMarkers({ role: "admin", permissions: [] }, { is_primary: false })).toBe(false);
  });
});

describe("isActingAdmin", () => {
  it("is false for non-admin accounts regardless of profile", () => {
    expect(isActingAdmin({ role: "user" }, { is_primary: true })).toBe(false);
    expect(isActingAdmin(null, null)).toBe(false);
  });
});
