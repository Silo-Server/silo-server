// @vitest-environment node

import { describe, expect, it } from "vitest";

import type { Profile } from "@/api/types";
import { avatarCategories, avatarPresetRef, legacyAvatarCategories } from "@/lib/profile-avatars";
import {
  ADVISORY_AGE_OPTIONS,
  applyKidsPreset,
  buildProfileAccessSummary,
  buildProfileRequestFromDraft,
  buildProfileUpdateFromDraft,
  canAddProfile,
  canSwitchProfile,
  clearKidsPreset,
  createProfileDraft,
} from "./profile-management";

function makeProfile(overrides: Partial<Profile> = {}): Profile {
  return {
    id: "profile-1",
    name: "Main",
    avatar: "",
    has_pin: false,
    is_child: false,
    is_primary: false,
    max_content_rating: "",
    quality_preference: "auto",
    language: "en",
    subtitle_language: "",
    subtitle_mode: "auto",
    show_forced_subtitles: true,
    auto_skip_intro: false,
    auto_skip_credits: false,
    library_restrictions_enabled: false,
    allowed_library_ids: null,
    max_playback_quality: "",
    created_at: "2026-04-06T00:00:00Z",
    updated_at: "2026-04-06T00:00:00Z",
    ...overrides,
  };
}

describe("profile-management", () => {
  it("seeds kids defaults from an unrestricted draft", () => {
    expect(
      applyKidsPreset(createProfileDraft(), {
        contentRatingTouched: false,
        libraryAccessTouched: false,
      }),
    ).toMatchObject({
      isChild: true,
      maxContentRating: "PG",
      libraryRestrictionsEnabled: true,
      allowedLibraryIDs: [],
    });
  });

  it("does not overwrite manual access changes when reapplying the kids preset", () => {
    const draft = createProfileDraft(
      makeProfile({
        max_content_rating: "PG-13",
        library_restrictions_enabled: true,
        allowed_library_ids: [9],
      }),
    );

    expect(
      applyKidsPreset(draft, {
        contentRatingTouched: true,
        libraryAccessTouched: true,
      }),
    ).toMatchObject({
      isChild: true,
      maxContentRating: "PG-13",
      libraryRestrictionsEnabled: true,
      allowedLibraryIDs: [9],
    });
  });

  it("keeps a server-only avatar through editing and rejects a mismatched preview", () => {
    const id = "farm-belted-calf";
    const preset = { id, label: "Calf", url: `/profile-avatars/${id}.png` };
    const categories = [{ id: "pasture", label: "Pasture", presets: [preset] }];
    expect(avatarCategories({ categories })).toEqual(categories);
    const profile = makeProfile({ avatar: avatarPresetRef(id) });
    expect(buildProfileUpdateFromDraft(createProfileDraft(profile)).avatar).toBe(profile.avatar);
    const signed = `/api/v2/profile-avatars/${id}.0f.png?exp=1&sig=a`;
    const picture = (image_url: string) =>
      avatarCategories({
        categories: [{ ...categories[0]!, presets: [{ ...preset, image_url }] }],
      })[0]!.presets[0]!.url;
    expect(picture(signed)).toBe(signed);
    expect(picture(`https://other.example${signed}`)).toBe(preset.url);
    preset.url = "/profile-avatars/farm-cow.png";
    expect(avatarCategories({ categories })).toEqual(legacyAvatarCategories);
  });

  it("clears access restrictions when the kids preset is turned off", () => {
    expect(
      clearKidsPreset(
        createProfileDraft(
          makeProfile({
            avatar: avatarPresetRef("farm-sheepdog"),
            is_child: true,
            max_content_rating: "PG",
            library_restrictions_enabled: true,
            allowed_library_ids: [2, 5],
            max_playback_quality: "1080p",
          }),
        ),
      ),
    ).toMatchObject({
      avatarPreset: "farm-sheepdog",
      isChild: false,
      maxContentRating: "",
      maxPlaybackQuality: "any",
      libraryRestrictionsEnabled: false,
      allowedLibraryIDs: [],
    });
  });

  it("builds a PATCH body that clears with null and omits an unchanged PIN", () => {
    const draft = createProfileDraft(
      makeProfile({
        avatar: avatarPresetRef("farm-sheepdog"),
        max_content_rating: "PG",
        max_playback_quality: "1080p",
        library_restrictions_enabled: true,
        allowed_library_ids: [3, 1],
      }),
    );

    const body = buildProfileUpdateFromDraft({
      ...draft,
      avatarPreset: "",
      maxContentRating: "",
      maxPlaybackQuality: "any",
    });

    expect(body).toEqual({
      name: draft.name,
      avatar: null,
      is_child: false,
      max_content_rating: null,
      max_playback_quality: null,
      library_restrictions_enabled: true,
      allowed_library_ids: ["1", "3"],
    });
    expect("pin" in body).toBe(false);
    expect(JSON.parse(JSON.stringify(body))).toMatchObject({ avatar: null });

    expect(buildProfileUpdateFromDraft({ ...draft, clearPin: true }).pin).toBeNull();
    expect(buildProfileUpdateFromDraft({ ...draft, pin: " 1234 " }).pin).toBe("1234");
    expect(buildProfileUpdateFromDraft({ ...draft, avatarPreset: "farm-sheepdog" })).toMatchObject({
      avatar: avatarPresetRef("farm-sheepdog"),
      max_content_rating: "PG",
      max_playback_quality: "1080p",
      allowed_library_ids: ["1", "3"],
    });
  });

  it("carries the advisory-age limit through drafts, requests and the summary", () => {
    const supported = { advisoryAgeSupported: true };
    const draft = createProfileDraft(makeProfile({ max_advisory_age: 10 }));
    expect(draft.maxAdvisoryAge).toBe(10);
    expect(buildProfileUpdateFromDraft(draft, supported).max_advisory_age).toBe(10);
    // The editor sends the member on a supporting server, so clearing it reaches it.
    expect(
      buildProfileUpdateFromDraft({ ...draft, maxAdvisoryAge: null }, supported).max_advisory_age,
    ).toBe(null);

    // A create body omits "no limit": the contract admits no null there.
    expect(
      buildProfileRequestFromDraft({ ...draft, name: "Kid" }, supported).max_advisory_age,
    ).toBe(10);
    expect(
      "max_advisory_age" in
        buildProfileRequestFromDraft({ ...draft, maxAdvisoryAge: null }, supported),
    ).toBe(false);

    // An older server rejects the unknown member, so it is never sent without
    // the capability, whatever the draft holds.
    expect("max_advisory_age" in buildProfileUpdateFromDraft(draft)).toBe(false);
    expect("max_advisory_age" in buildProfileRequestFromDraft(draft)).toBe(false);

    expect(
      buildProfileAccessSummary(makeProfile({ max_content_rating: "PG", max_advisory_age: 10 }))
        .text,
    ).toBe("PG max · Advisory age 10 max · All libraries · Any quality");
    expect(createProfileDraft(makeProfile()).maxAdvisoryAge).toBeNull();
  });

  it("carries the require-advisory-age option only alongside a limit", () => {
    const supported = { advisoryAgeSupported: true, requireAdvisoryAgeSupported: true };
    const draft = createProfileDraft(
      makeProfile({ max_advisory_age: 10, require_advisory_age: true }),
    );
    expect(draft.requireAdvisoryAge).toBe(true);
    expect(buildProfileUpdateFromDraft(draft, supported).require_advisory_age).toBe(true);
    expect(
      buildProfileRequestFromDraft({ ...draft, name: "Kid" }, supported).require_advisory_age,
    ).toBe(true);

    // Clearing the limit clears the option with it, so a later limit does not
    // silently come back strict.
    expect(
      buildProfileUpdateFromDraft({ ...draft, maxAdvisoryAge: null }, supported)
        .require_advisory_age,
    ).toBe(false);
    expect(
      "require_advisory_age" in
        buildProfileRequestFromDraft({ ...draft, maxAdvisoryAge: null }, supported),
    ).toBe(false);

    // Never sent to a server that does not report it, even one that has the
    // limit: it rejects unknown members.
    const limitOnly = { advisoryAgeSupported: true };
    expect("require_advisory_age" in buildProfileUpdateFromDraft(draft, limitOnly)).toBe(false);
    expect("require_advisory_age" in buildProfileRequestFromDraft(draft, limitOnly)).toBe(false);

    expect(
      buildProfileAccessSummary(
        makeProfile({ max_content_rating: "PG", max_advisory_age: 10, require_advisory_age: true }),
      ).text,
    ).toBe("PG max · Advisory age 10 max, rated titles only · All libraries · Any quality");
    expect(clearKidsPreset(draft).requireAdvisoryAge).toBe(false);
  });

  it("clears the advisory-age limit with the other kids restrictions", () => {
    const draft = createProfileDraft(makeProfile({ is_child: true, max_advisory_age: 8 }));
    expect(clearKidsPreset(draft).maxAdvisoryAge).toBeNull();
    // Turning the kids preset on leaves the limit to the manager.
    expect(
      applyKidsPreset(createProfileDraft(), {
        contentRatingTouched: false,
        libraryAccessTouched: false,
      }).maxAdvisoryAge,
    ).toBeNull();
  });

  it("carries the requests switch through drafts, requests and the summary", () => {
    const supported = { requestsAllowedSupported: true };
    // A profile from a server that predates the switch counts as allowed.
    expect(createProfileDraft(makeProfile()).requestsAllowed).toBe(true);
    expect(createProfileDraft().requestsAllowed).toBe(true);

    const blocked = createProfileDraft(makeProfile({ requests_allowed: false }));
    expect(blocked.requestsAllowed).toBe(false);
    expect(buildProfileUpdateFromDraft(blocked, supported).requests_allowed).toBe(false);
    expect(
      buildProfileUpdateFromDraft({ ...blocked, requestsAllowed: true }, supported)
        .requests_allowed,
    ).toBe(true);
    expect(
      buildProfileRequestFromDraft({ ...blocked, name: "Kid" }, supported).requests_allowed,
    ).toBe(false);
    // A new profile is allowed by default, so the member is left out.
    expect(
      "requests_allowed" in
        buildProfileRequestFromDraft({ ...blocked, name: "Kid", requestsAllowed: true }, supported),
    ).toBe(false);
    // Never sent to a server that does not accept it.
    expect("requests_allowed" in buildProfileUpdateFromDraft(blocked)).toBe(false);
    expect("requests_allowed" in buildProfileRequestFromDraft({ ...blocked, name: "Kid" })).toBe(
      false,
    );

    expect(buildProfileAccessSummary(makeProfile({ requests_allowed: false })).text).toBe(
      "Any content · All libraries · Any quality · No requests",
    );
  });

  it("carries excluded tags through drafts, requests and the summary", () => {
    const supported = { excludedTagsSupported: true };
    expect(createProfileDraft(makeProfile()).excludedTagsEnabled).toBe(false);

    const hiding = createProfileDraft(makeProfile({ excluded_tags: ["Gore", "Scary"] }));
    expect(hiding.excludedTagsEnabled).toBe(true);
    expect(buildProfileUpdateFromDraft(hiding, supported).excluded_tags).toBeUndefined();
    // Switched off, the update clears them.
    const off = { ...hiding, excludedTagsEnabled: false };
    expect(buildProfileUpdateFromDraft(off, supported).excluded_tags).toEqual([]);
    expect(
      buildProfileRequestFromDraft({ ...hiding, name: "Teen" }, supported).excluded_tags,
    ).toEqual(["Gore", "Scary"]);
    expect(
      "excluded_tags" in buildProfileRequestFromDraft({ ...off, name: "Teen" }, supported),
    ).toBe(false);
    // Never sent to a server that does not accept it.
    expect("excluded_tags" in buildProfileUpdateFromDraft(hiding)).toBe(false);

    expect(buildProfileAccessSummary(makeProfile({ excluded_tags: ["Gore", "Scary"] })).text).toBe(
      "Any content · All libraries · Any quality · Hides 2 tags",
    );
  });

  it("turns requests off with the kids preset unless set by hand", () => {
    const kids = applyKidsPreset(createProfileDraft(), {
      contentRatingTouched: false,
      libraryAccessTouched: false,
    });
    expect(kids.requestsAllowed).toBe(false);
    expect(clearKidsPreset(kids).requestsAllowed).toBe(true);
    expect(
      applyKidsPreset(createProfileDraft(), {
        contentRatingTouched: false,
        libraryAccessTouched: false,
        requestsTouched: true,
      }).requestsAllowed,
    ).toBe(true);
  });

  it("offers every limit the server accepts", () => {
    const ages = ADVISORY_AGE_OPTIONS.flatMap((option) =>
      option.value === null ? [] : [option.value],
    );
    expect(ADVISORY_AGE_OPTIONS[0]).toEqual({ value: null, label: "No limit" });
    // Exactly the server's range, so any stored limit has a matching option.
    expect(ages).toEqual(Array.from({ length: 21 }, (_, index) => index + 1));
  });

  it.each([
    { count: 1, max: 1, want: false },
    { count: 0, max: 1, want: true },
    { count: 3, max: null, want: true },
  ])("allows another profile for $count of $max: $want", ({ count, max, want }) => {
    expect(canAddProfile(count, max)).toBe(want);
  });

  it.each([
    { count: 1, max: 1, want: false },
    { count: 2, max: 2, want: true },
    { count: 1, max: 2, want: true },
    { count: 1, max: null, want: true },
  ])("offers Switch Profile for $count of $max: $want", ({ count, max, want }) => {
    expect(canSwitchProfile(count, max)).toBe(want);
  });
});
