import { afterEach, beforeEach, describe, expect, it } from "vitest";

import type { User } from "@/api/types";
import { belongsToSomeoneElse, markEntry, personId, showPage } from "./pageOwner";

const page = (key: string, pathname: string, search = "") => ({ key, pathname, search, hash: "" });
const visit = (location: ReturnType<typeof page>) =>
  window.history.pushState(
    { key: location.key },
    "",
    `${location.pathname}${location.search}` || "/",
  );

describe("belongsToSomeoneElse", () => {
  let leave: () => void;
  beforeEach(() => {
    const search = page("k1", "/catalog", "?q=surprise+party");
    visit(search);
    leave = showPage(search, "ana");
  });
  afterEach(() => leave());

  it("keeps a page left before it loaded", () => {
    const title = page("k2", "/item/9");
    visit(title);
    markEntry();
    leave();
    expect(belongsToSomeoneElse(title, "ben")).toBe(true);
    expect(belongsToSomeoneElse(title, "ana")).toBe(false);
  });

  it("leaves an address opened after the person left to whoever opens it", () => {
    leave();
    const link = page("k3", "/item/9");
    visit(link);
    markEntry();
    expect(belongsToSomeoneElse(link, "ben")).toBe(false);
  });

  it.each([
    ["a settings page", page("k4", "/settings/profiles"), false],
    [
      "a settings page opened for one collection",
      page("k5", "/settings/home-screen", "?add=c1"),
      true,
    ],
  ])("treats %s as someone's own only when its address says more", (_name, location, expected) => {
    visit(location);
    leave = showPage(location, "ana");
    expect(belongsToSomeoneElse(location, "ben")).toBe(expected);
  });
});

it("tells an administrator viewing as an account from the account's own person", () => {
  const profile = { id: "p-1" };
  const own: Pick<User, "id" | "impersonation"> = { id: 7 };
  const viewed = {
    id: 7,
    impersonation: { active: true, impersonator_user_id: 1, impersonator_username: "admin" },
  };
  expect(personId(viewed, profile)).not.toBe(personId(own, profile));
  expect(personId(own, null)).toBeNull();
});
