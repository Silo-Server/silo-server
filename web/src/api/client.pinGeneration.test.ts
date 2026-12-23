import { afterEach, beforeEach, expect, it, vi } from "vitest";

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  vi.resetModules();
});
afterEach(() => vi.restoreAllMocks());

it("advances synchronously on proof installation, replacement, removal and reinstall", async () => {
  const client = await import("./client");
  client.setAccessToken("account");
  client.setProfileId("profile");
  const initial = client.captureProfileRequestContext()!;
  let prior = initial.profileTokenGeneration!;
  for (const proof of [
    "first-private-proof",
    "replacement-private-proof",
    null,
    "first-private-proof",
  ]) {
    client.setProfileToken(proof);
    expect(client.getProfileTokenGeneration()).toBe(prior + 1);
    const captured = client.captureProfileRequestContext()!;
    expect(captured.profileTokenGeneration).toBe(prior + 1);
    expect(captured.profileToken).toBe(proof);
    expect(captured.authContextVersion).toBe(initial.authContextVersion);
    expect(captured.profileId).toBe(initial.profileId);
    expect(client.isProfileRequestContextCurrent(initial)).toBe(true);
    const key = [
      captured.serverOrigin,
      captured.authContextVersion,
      captured.profileId,
      captured.profileTokenGeneration,
    ];
    expect(JSON.stringify(key)).not.toContain("private-proof");
    prior = captured.profileTokenGeneration!;
  }
  expect(initial.profileTokenGeneration).toBeLessThan(prior);
  const current = client.captureProfileRequestContext()!;
  client.setProfileToken(current.profileToken);
  expect(client.getProfileTokenGeneration()).toBe(prior + 1);
  expect(client.isCapturedProfileAuthorityActive(current)).toBe(true);
});

it("advances before current-proof rejection notifies listeners, but ignores old rejections", async () => {
  const client = await import("./client");
  client.setAccessToken("account");
  client.setProfileId("profile");
  client.setProfileToken("old-proof");
  const old = client.captureProfileRequestContext()!;
  client.setProfileToken("current-proof");
  const current = client.captureProfileRequestContext()!;
  const notified = vi.fn(() => {
    expect(client.getProfileToken()).toBeNull();
    expect(client.getProfileTokenGeneration()).toBe(current.profileTokenGeneration! + 1);
  });
  client.onProfileUnverified(notified);
  client.reportProfileUnverified(old.profileId, old.profileToken, old);
  expect(client.getProfileTokenGeneration()).toBe(current.profileTokenGeneration);
  expect(notified).not.toHaveBeenCalled();
  client.reportProfileUnverified(current.profileId, current.profileToken, current);
  expect(notified).toHaveBeenCalledOnce();
  expect(localStorage.getItem("profile_token")).toBeNull();
  expect(sessionStorage.getItem("profile_token")).toBeNull();
  client.onProfileUnverified(null);
});

it.each(["shared", "tab"])(
  "requires a new selection after reloading during PIN verification (%s)",
  async (scope) => {
    if (scope === "tab") localStorage.setItem("silo-profile-launch", "ask");
    const client = await import("./client");
    const { storage } = await import("../utils/storage");
    client.setAccessToken("account");
    client.setProfileId("main");
    storage.set(storage.KEYS.CURRENT_PROFILE, JSON.stringify({ id: "main" }));
    client.setProfileToken("expired");
    const active = client.captureProfileRequestContext()!;
    const prompt = new AbortController();
    client.reportProfileUnverified(active.profileId, active.profileToken, active, prompt.signal);

    vi.resetModules();
    const restored = await import("./client");
    restored.setAccessToken("account");
    expect(storage.get(storage.KEYS.CURRENT_PROFILE)).toBeNull();
    expect(restored.captureProfileRequestContext()).toBeNull();
  },
);
