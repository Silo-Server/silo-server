import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { User } from "@/api/types";
import {
  belongsToSomeoneElse,
  leavePageTarget,
  markEntry,
  personId,
  resetPageOwner,
  showPage,
} from "./pageOwner";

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
    resetPageOwner();
    const search = page("k1", "/catalog", "?q=surprise+party");
    visit(search);
    leave = showPage(search, "ana");
  });
  afterEach(() => leave());

  it("keeps a page left before it loaded", () => {
    const title = page("k2", "/item/9");
    visit(title);
    markEntry(title);
    leave();
    expect(belongsToSomeoneElse(title, "ben")).toBe(true);
    expect(belongsToSomeoneElse(title, "ana")).toBe(false);
  });

  it("leaves an address opened after the person left to whoever opens it", () => {
    leave();
    const link = page("k3", "/item/9");
    visit(link);
    markEntry(link);
    expect(belongsToSomeoneElse(link, "ben")).toBe(false);
  });

  // "Skip to content" adds an entry the router did not make, so it has no key of its own.
  it("tells one person's skip link on a page from the next person's", () => {
    const skipped = { ...page("default", "/calendar"), hash: "#main-content" };
    const skipAs = (person: string, key: string) => {
      const calendar = page(key, "/calendar");
      visit(calendar);
      leave = showPage(calendar, person);
      window.history.pushState(null, "", "/calendar#main-content");
      markEntry(skipped);
    };
    skipAs("ana", "k6");
    const anas = window.history.state as unknown;
    leave();
    skipAs("ben", "k7");
    expect(belongsToSomeoneElse(skipped, "ben")).toBe(false);

    window.history.replaceState(anas, "");
    expect(belongsToSomeoneElse(skipped, "ben")).toBe(true);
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

describe("after a reload", () => {
  const search = page("k1", "/catalog", "?q=surprise+party");

  /** The module as a new page load finds it: no memory, the tab's history and storage. */
  async function reloaded() {
    vi.resetModules();
    return import("./pageOwner");
  }

  beforeEach(() => {
    resetPageOwner();
    visit(search);
  });
  afterEach(() => vi.restoreAllMocks());

  // The guard renders again while the sign-in page is still loading.
  it("keeps the page out of the address once its history entry is replaced", async () => {
    showPage(search, "ana")();
    const { leavePageTarget } = await reloaded();
    expect(leavePageTarget("/login", search)).toBe("/login");
    window.history.replaceState({ key: "k9" }, "", "/login");
    expect(leavePageTarget("/login", search)).toBe("/login");
  });

  it("keeps a link in the address once its history entry is replaced", () => {
    const target = "/login?redirect=%2Fcatalog%3Fq%3Dsurprise%2Bparty";
    expect(leavePageTarget("/login", search)).toBe(target);
    window.history.replaceState({ key: "k9" }, "", target);
    expect(leavePageTarget("/login", search)).toBe(target);
  });

  it("still knows the owner when the browser refused to keep it in the history", async () => {
    vi.spyOn(window.history, "replaceState").mockImplementation(() => {
      throw new DOMException("The operation is insecure.", "SecurityError");
    });
    showPage(search, "ana")();
    showPage(page("k2", "/calendar"), "ana")();
    expect(belongsToSomeoneElse(search, "ben")).toBe(true);
    const { belongsToSomeoneElse: afterReload } = await reloaded();
    expect(afterReload(search, "ben")).toBe(true);
    expect(afterReload(search, "ana")).toBe(false);
  });
});
