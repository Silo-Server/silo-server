import { describe, expect, it, vi } from "vitest";
import type { Profile, User } from "../api/types";
import { V2ProblemError, V2TimeoutError } from "../api/v2/request";
import {
  endImpersonationWithRecovery,
  getBootstrapProfile,
  initializeAuthSession,
} from "./useAuth";

function makeProfile(overrides: Partial<Profile> = {}): Profile {
  return {
    id: "profile-1",
    name: "Alex",
    avatar: "",
    has_pin: false,
    is_child: false,
    is_primary: true,
    max_content_rating: "",
    quality_preference: "1080p",
    language: "en",
    subtitle_language: "",
    subtitle_mode: "auto",
    show_forced_subtitles: true,
    auto_skip_intro: false,
    auto_skip_credits: false,
    library_restrictions_enabled: false,
    allowed_library_ids: [],
    max_playback_quality: "",
    created_at: "2024-01-01T00:00:00Z",
    updated_at: "2024-01-01T00:00:00Z",
    ...overrides,
  };
}

describe("initializeAuthSession", () => {
  it.each([
    [
      "a v2 401",
      new V2ProblemError("getCurrentUser", {
        type: "https://siloserver.org/docs/api/v2/problems/authentication_required",
        title: "Authentication required",
        status: 401,
        detail: "expired",
        instance: "/api/v2/account/me",
      }),
    ],
  ])("recovers the preserved admin session when init meets %s", async (_kind, error) => {
    const bootstrapAccessToken = vi.fn<() => Promise<boolean>>().mockResolvedValue(true);
    const fetchCurrentUser = vi.fn<() => Promise<User>>().mockRejectedValue(error);
    const applyCurrentUser = vi.fn();
    const restoreProfile = vi.fn();
    const recoverPreservedAdminSession = vi.fn<() => Promise<boolean>>().mockResolvedValue(true);
    const clearTokens = vi.fn();
    const clearActiveAuthState = vi.fn();

    await initializeAuthSession({
      refreshToken: "impersonated-refresh",
      hasStoredImpersonationAdminSession: true,
      bootstrapAccessToken,
      fetchCurrentUser,
      applyCurrentUser,
      restoreProfile,
      recoverPreservedAdminSession,
      clearTokens,
      clearActiveAuthState,
    });

    expect(fetchCurrentUser).toHaveBeenCalledTimes(1);
    expect(recoverPreservedAdminSession).toHaveBeenCalledTimes(1);
    expect(restoreProfile).toHaveBeenCalledTimes(1);
    expect(applyCurrentUser).not.toHaveBeenCalled();
    expect(clearTokens).not.toHaveBeenCalled();
    expect(clearActiveAuthState).not.toHaveBeenCalled();
  });
});

describe("initializeAuthSession when the account read fails", () => {
  async function run(
    fetchCurrentUser: () => Promise<User>,
    hasStoredImpersonationAdminSession = false,
  ) {
    const calls = {
      clearTokens: vi.fn(),
      clearActiveAuthState: vi.fn(),
      markRestoreUnavailable: vi.fn(),
      recoverPreservedAdminSession: vi.fn<() => Promise<boolean>>().mockResolvedValue(false),
      applyCurrentUser: vi.fn(),
    };
    await initializeAuthSession({
      refreshToken: "refresh-token",
      hasStoredImpersonationAdminSession,
      bootstrapAccessToken: () => Promise.resolve(true),
      fetchCurrentUser,
      applyCurrentUser: calls.applyCurrentUser,
      restoreProfile: vi.fn(),
      recoverPreservedAdminSession: calls.recoverPreservedAdminSession,
      clearTokens: calls.clearTokens,
      clearActiveAuthState: calls.clearActiveAuthState,
      markRestoreUnavailable: calls.markRestoreUnavailable,
    });
    return calls;
  }

  it.each([
    ["a timeout", new V2TimeoutError("getCurrentUser", 30_000)],
    [
      "a 503",
      new V2ProblemError("getCurrentUser", {
        type: "https://siloserver.org/docs/api/v2/problems/dependency_unavailable",
        title: "Unavailable",
        status: 503,
        detail: "Try later.",
        instance: "/api/v2/account/me",
      }),
    ],
  ])("keeps the restored session when the read fails with %s", async (_kind, error) => {
    const calls = await run(vi.fn<() => Promise<User>>().mockRejectedValue(error), true);
    expect(calls.markRestoreUnavailable).toHaveBeenCalledTimes(1);
    expect(calls.clearTokens).not.toHaveBeenCalled();
    expect(calls.clearActiveAuthState).not.toHaveBeenCalled();
    expect(calls.recoverPreservedAdminSession).not.toHaveBeenCalled();
    expect(calls.applyCurrentUser).not.toHaveBeenCalled();
  });
});

describe("getBootstrapProfile", () => {
  it("returns null when the only profile is PIN protected", () => {
    expect(getBootstrapProfile([makeProfile({ has_pin: true })])).toBeNull();
  });
});

describe("endImpersonationWithRecovery", () => {
  it.each([
    [
      "a v2 409 conflict",
      new V2ProblemError("endImpersonation", {
        type: "https://siloserver.org/docs/api/v2/problems/conflict",
        title: "Conflict",
        status: 409,
        detail: "No active impersonation session.",
        instance: "urn:silo:request:000000000000000000000027",
      }),
    ],
  ])(
    "restores the preserved admin session when ending impersonation fails with %s",
    async (_kind, error) => {
      const endImpersonationRequest = vi.fn<() => Promise<void>>().mockRejectedValue(error);
      const loadStoredImpersonationAdminSession = vi.fn().mockReturnValue({
        accessToken: "admin-access",
        refreshToken: "admin-refresh",
        returnPath: "/admin/users/42",
      });
      const restoreAdminUser = vi.fn<() => Promise<boolean>>().mockResolvedValue(true);
      const followBrowserSession = vi.fn();
      const clearActiveAuthState = vi.fn();

      await endImpersonationWithRecovery({
        isCurrent: () => true,
        endImpersonationRequest,
        loadStoredImpersonationAdminSession,
        restoreAdminUser,
        followBrowserSession,
        clearActiveAuthState,
      });

      expect(endImpersonationRequest).toHaveBeenCalledTimes(1);
      expect(loadStoredImpersonationAdminSession).toHaveBeenCalledTimes(1);
      expect(restoreAdminUser).toHaveBeenCalledWith({
        accessToken: "admin-access",
        refreshToken: "admin-refresh",
        returnPath: "/admin/users/42",
      });
      expect(followBrowserSession).not.toHaveBeenCalled();
      expect(clearActiveAuthState).not.toHaveBeenCalled();
    },
  );
});
