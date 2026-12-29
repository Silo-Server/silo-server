import { beforeEach, expect, it } from "vitest";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { captureEventsAuthority, isEventsAuthorityActive } from "./eventsSocket";

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("session-access");
  setProfileId(null);
  setProfileToken(null);
});
it("captures account-only authority and refuses it after profile selection", () => {
  const authority = captureEventsAuthority()!;
  expect(authority.profileId).toBe("");
  expect(isEventsAuthorityActive(authority)).toBe(true);
  setProfileId("selected");
  expect(isEventsAuthorityActive(authority)).toBe(false);
});
