import { describe, expect, it } from "vitest";

import { signupAvailability } from "./signupAvailability";

const read = (signup?: string, localLogin?: string) =>
  signupAvailability({
    ...(signup === undefined ? {} : { "signup.enabled": signup }),
    ...(localLogin === undefined ? {} : { "auth.local_password_login": localLogin }),
  });

describe("signupAvailability", () => {
  it.each([
    ["true", "true", true, true],
    ["true", "false", false, false],
    ["false", "true", true, false],
    ["false", "false", false, false],
    // A server without the password switch: passwords are on.
    ["true", undefined, true, true],
    [undefined, undefined, true, false],
  ])("signups %s, passwords %s", (signup, localLogin, localLoginOn, signupsOpen) => {
    expect(read(signup, localLogin)).toEqual({ localLoginOn, signupsOpen });
  });

  it("claims nothing before the settings are read", () => {
    expect(signupAvailability(undefined)).toBeUndefined();
  });
});
