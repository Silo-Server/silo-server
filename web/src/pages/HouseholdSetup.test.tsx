/**
 * Household setup can run before any profile is acting, for example after an
 * invite into a household with several profiles. The tag list is read as a
 * profile, so the editor leaves out the tag picker until one is acting.
 */
import { fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { useAuth } from "@/hooks/useAuth";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());

type AuthState = ReturnType<typeof useAuth>;
let auth: Partial<AuthState>;
vi.mock("@/hooks/useAuth", async () => {
  const actual = await vi.importActual<typeof import("@/hooks/useAuth")>("@/hooks/useAuth");
  return { ...actual, useAuth: () => auth as AuthState };
});
vi.mock("@/hooks/queries/libraries", () => ({
  useAvailableUserLibraries: () => ({ data: [] }),
}));
vi.mock("@/lib/onboarding", () => ({
  isHouseholdSetupDone: () => false,
  setHouseholdSetupDone: () => {},
}));

import HouseholdSetup from "@/pages/HouseholdSetup";

installV2Recorder();

class NoResizeObserver implements ResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}
beforeEach(() => vi.stubGlobal("ResizeObserver", NoResizeObserver));

function v2Profile(id: string, name: string, isPrimary: boolean) {
  return {
    id,
    sync_id: null,
    name,
    avatar: "",
    avatar_url: "",
    avatar_source: "none",
    has_pin: false,
    is_child: !isPrimary,
    is_primary: isPrimary,
    max_content_rating: "",
    max_advisory_age: null,
    require_advisory_age: false,
    requests_allowed: true,
    excluded_tags: [],
    quality_preference: "auto",
    language: "en",
    preferred_metadata_language: "",
    subtitle_language: "",
    subtitle_mode: "auto",
    auto_skip_intro: true,
    auto_skip_credits: false,
    auto_skip_recap: false,
    auto_play_next_preview: false,
    show_forced_subtitles: false,
    library_restrictions_enabled: false,
    allowed_library_ids: [],
    max_playback_quality: "",
    created_at: "2026-01-02T03:04:05.000Z",
    updated_at: "2026-01-02T03:04:05.000Z",
  };
}

function show(actingProfileId: string | null) {
  const items = [v2Profile("p-owner", "Owner", true), v2Profile("p-kid", "Kid", false)];
  v2Recorder.answer("GET /api/v2/profiles", {
    items,
    avatar_upload_enabled: false,
    max_advisory_age_supported: true,
    require_advisory_age_supported: true,
    requests_allowed_supported: true,
    excluded_tags_supported: true,
    farm_avatars_supported: false,
  });
  v2Recorder.answer("GET /api/v2/catalog/custom-tags", {
    items: [{ tag: "Gore", title_count: 2 }],
  });
  auth = {
    user: { id: 1 } as AuthState["user"],
    loading: false,
    selectProfile: () => {},
    profile: actingProfileId
      ? ({ id: actingProfileId, name: "Owner" } as AuthState["profile"])
      : null,
  };
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <MemoryRouter>
        <HouseholdSetup />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("HouseholdSetup tag picker", () => {
  it("leaves out the tag picker while no profile is acting", async () => {
    show(null);
    fireEvent.click(await screen.findByRole("button", { name: /Kid/ }));
    expect(await screen.findByRole("button", { name: "Save profile" })).toBeInTheDocument();
    expect(screen.queryByRole("switch", { name: "Hide titles with tags" })).toBeNull();
    expect(v2Recorder.callsOf("GET /api/v2/catalog/custom-tags")).toHaveLength(0);
  });

  it("offers the tag picker once a profile is acting", async () => {
    show("p-owner");
    fireEvent.click(await screen.findByRole("button", { name: /Kid/ }));
    expect(
      await screen.findByRole("switch", { name: "Hide titles with tags" }),
    ).toBeInTheDocument();
  });
});
