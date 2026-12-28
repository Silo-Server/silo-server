import {
  replaceEqualDeep,
  useQuery,
  useMutation,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";
import {
  captureSessionIdentity,
  isSessionIdentityCurrent,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type { AdminSession, Profile } from "@/api/types";
import type { components } from "@/api/v2/schema";
import { v2, v2ErrorText, type V2Body, type V2Result } from "@/api/v2/request";
import { profileKeys } from "./keys";
import {
  cancelHouseholdProfileRead,
  invalidateRequestPolicy,
  nextRequestPolicyOrder,
  type RequestPolicyRead,
} from "./requestPolicyRefresh";
import { toast } from "sonner";
import { t, useAppLanguage } from "@/i18n";
import { avatarCategories, legacyAvatarCategories } from "@/lib/profile-avatars";

/** Empty until the server answers, so the public pictures load only on a server without the catalog. */
export function useAvatarCategories(enabled: boolean) {
  const locale = useAppLanguage();
  const { data, isPending } = useQuery({
    queryKey: profileKeys.avatarCatalog(locale),
    queryFn: ({ signal }) =>
      v2("GET /api/v2/profiles/avatar-catalog", { query: { locale }, signal }),
    enabled,
    retry: false,
    staleTime: 5 * 60_000,
    select: avatarCategories,
  });
  return data ?? (isPending ? [] : legacyAvatarCategories);
}

function replaceProfileInList(profiles: Profile[] | undefined, updatedProfile: Profile) {
  if (!profiles || profiles.length === 0) {
    return [updatedProfile];
  }
  let replaced = false;
  const nextProfiles = profiles.map((profile) => {
    if (profile.id !== updatedProfile.id) {
      return profile;
    }
    replaced = true;
    return updatedProfile;
  });
  if (!replaced) {
    nextProfiles.push(updatedProfile);
  }
  return nextProfiles;
}

/** The PATCH body of the v2 updateProfile operation: omitted leaves a member unchanged, null clears it. */
export type ProfileUpdate = V2Body<"PATCH /api/v2/profiles/{id}">;

/** The POST body of the v2 createProfile operation. */
export type ProfileCreate = V2Body<"POST /api/v2/profiles">;

/** The answer of the v2 verifyProfilePIN operation. */
export type ProfileVerification = V2Result<"POST /api/v2/profiles/{id}/verify-pin">;

/** The profile list as the app models it: the profiles plus the server's profile capabilities. */
export interface ProfileList {
  profiles: Profile[];
  /** Read and observation orders for the active block, plus the latest allowed record. */
  requestPolicy?: Record<
    string,
    { blockOrder?: number; blockRead?: RequestPolicyRead; allowedRead?: RequestPolicyRead }
  >;
  /** The order of the accepted local save for a profile's server timestamp. */
  profileSaveOrders?: Record<string, { updatedAt: number; order: number }>;
  avatar_upload_enabled: boolean;
  /**
   * Whether the server accepts and enforces `max_advisory_age`. The profile
   * operations reject unknown members, so the editor neither shows the control
   * nor sends the member unless this is true.
   */
  max_advisory_age_supported: boolean;
  /**
   * Whether the server accepts and enforces `require_advisory_age`. Reported
   * separately because it arrived after the limit itself.
   */
  require_advisory_age_supported: boolean;
  farm_avatars_supported: boolean;
  /** Whether the server accepts and enforces `requests_allowed`. */
  requests_allowed_supported: boolean;
  /** Whether the server accepts and enforces `excluded_tags`. */
  excluded_tags_supported: boolean;
  /**
   * The household profile limit createProfile enforces, or null when the
   * server did not report one (an older server, or a limit it could not
   * read). See canAddProfile.
   */
  max_profiles: number | null;
}

/**
 * Projects a v2 profile onto the `Profile` shape the profile list, the
 * session, and the editor read. Library ids are the same ids as strings.
 */
export function profileFromV2(profile: components["schemas"]["Profile"]): Profile {
  return {
    id: profile.id,
    sync_id: profile.sync_id,
    name: profile.name,
    avatar: profile.avatar,
    avatar_url: profile.avatar_url,
    avatar_source: profile.avatar_source,
    has_pin: profile.has_pin,
    is_child: profile.is_child,
    is_primary: profile.is_primary,
    max_content_rating: profile.max_content_rating,
    max_advisory_age: profile.max_advisory_age ?? null,
    require_advisory_age: profile.require_advisory_age ?? false,
    requests_allowed: profile.requests_allowed ?? true,
    excluded_tags: profile.excluded_tags ?? [],
    quality_preference: profile.quality_preference,
    language: profile.language,
    preferred_metadata_language: profile.preferred_metadata_language,
    subtitle_language: profile.subtitle_language,
    subtitle_mode: profile.subtitle_mode,
    show_forced_subtitles: profile.show_forced_subtitles,
    auto_skip_intro: profile.auto_skip_intro,
    auto_skip_credits: profile.auto_skip_credits,
    auto_skip_recap: profile.auto_skip_recap,
    auto_play_next_preview: profile.auto_play_next_preview,
    library_restrictions_enabled: profile.library_restrictions_enabled,
    allowed_library_ids: profile.allowed_library_ids.map(Number),
    max_playback_quality: profile.max_playback_quality,
    created_at: profile.created_at,
    updated_at: profile.updated_at,
  };
}

function optionalNumber(value: string | null): number | undefined {
  return value === null ? undefined : Number(value);
}

/**
 * Projects a v2 playback session onto the `AdminSession` shape the session
 * panels share with the admin activity views. Numeric v1 identifiers are the
 * same ids rendered as strings on v2.
 */
export function sessionFromV2(session: components["schemas"]["PlaybackSession"]): AdminSession {
  const { id, user_id, media_file_id, requested_media_file_id, profile_id, ...rest } = session;
  return {
    ...rest,
    session_id: id,
    // v2 reports a session with no profile as null; the shared admin shape
    // predates that and spells it as the empty string v1 emitted.
    profile_id: profile_id ?? "",
    user_id: Number(user_id),
    media_file_id: Number(media_file_id),
    requested_media_file_id: Number(requested_media_file_id),
    routing_execution_node_id: optionalNumber(session.routing_execution_node_id),
    routing_egress_node_id: optionalNumber(session.routing_egress_node_id),
  };
}

export async function listProfiles(signal?: AbortSignal): Promise<ProfileList> {
  const list = await v2("GET /api/v2/profiles", { signal });
  return {
    profiles: list.items.map(profileFromV2),
    avatar_upload_enabled: list.avatar_upload_enabled,
    // Absent on a server that predates the advisory-age limit.
    max_advisory_age_supported: list.max_advisory_age_supported === true,
    // Absent on a server that predates the require-advisory-age option.
    require_advisory_age_supported: list.require_advisory_age_supported === true,
    farm_avatars_supported: list.farm_avatars_supported === true,
    // Absent on a server that predates the per-profile requests switch.
    requests_allowed_supported: list.requests_allowed_supported === true,
    excluded_tags_supported: list.excluded_tags_supported === true,
    // Absent on a server that predates reporting the profile limit.
    max_profiles: list.max_profiles ?? null,
  };
}

function rememberRequestPolicy(
  list: ProfileList,
  previous: ProfileList | undefined,
  read: RequestPolicyRead,
  confirmedBlockId?: string,
): ProfileList {
  const requestPolicy: NonNullable<ProfileList["requestPolicy"]> = {};
  const previousProfiles = new Map(previous?.profiles.map((profile) => [profile.id, profile]));
  const profiles = list.profiles.map((incoming) => {
    const existing = previousProfiles.get(incoming.id);
    // Discard a strictly older record, and reuse identical records even when
    // they come from another response. Distinct edits can share a timestamp.
    const profile =
      existing && Date.parse(existing.updated_at) > Date.parse(incoming.updated_at)
        ? existing
        : replaceEqualDeep(existing, incoming);
    const prior = previous?.requestPolicy?.[profile.id];
    const changed = profile !== existing;
    if (profile.requests_allowed === false) {
      // The list can miss an intervening unblock that status saw. A changed
      // blocked record still counts as fresh evidence in that case.
      requestPolicy[profile.id] =
        !changed && profile.id !== confirmedBlockId && prior?.blockOrder !== undefined
          ? prior
          : { blockOrder: read.started, blockRead: read };
    } else {
      // Conversely, status may have seen a block that the list missed.
      requestPolicy[profile.id] = {
        blockOrder: prior?.blockOrder,
        allowedRead: changed ? read : prior?.allowedRead,
      };
    }
    return profile;
  });
  return { ...list, profiles, requestPolicy };
}

async function readHouseholdProfiles(
  client: QueryClient,
  signal: AbortSignal,
): Promise<ProfileList> {
  const started = nextRequestPolicyOrder(client);
  const list = await listProfiles(signal);
  const previous = client.getQueryData<ProfileList>(profileKeys.list());
  return rememberRequestPolicy(
    { ...list, profileSaveOrders: previous?.profileSaveOrders },
    previous,
    { started, completed: nextRequestPolicyOrder(client) },
  );
}

export function cacheHouseholdProfile(
  client: QueryClient,
  updated: Profile,
  saveOrder: number,
  confirmedBlock = false,
): void {
  const current = client.getQueryData<ProfileList>(profileKeys.list());
  const existing = current?.profiles.find((profile) => profile.id === updated.id);
  const previousSave = current?.profileSaveOrders?.[updated.id];
  const cachedTime = Date.parse(existing?.updated_at ?? "");
  const savedTime = Date.parse(updated.updated_at);
  // The server timestamp takes precedence. Save order only breaks ties
  // between responses at the same server revision.
  const earlierSave = previousSave?.updatedAt === savedTime && saveOrder < previousSave.order;
  if (cachedTime > savedTime || (cachedTime === savedTime && earlierSave)) return;

  cancelHouseholdProfileRead(client);
  const order = nextRequestPolicyOrder(client);
  client.setQueryData<ProfileList>(
    profileKeys.list(),
    rememberRequestPolicy(
      {
        profiles: replaceProfileInList(current?.profiles, updated),
        profileSaveOrders: {
          ...current?.profileSaveOrders,
          [updated.id]: { updatedAt: savedTime, order: saveOrder },
        },
        avatar_upload_enabled: current?.avatar_upload_enabled ?? false,
        max_advisory_age_supported: current?.max_advisory_age_supported ?? false,
        require_advisory_age_supported: current?.require_advisory_age_supported ?? false,
        farm_avatars_supported: current?.farm_avatars_supported ?? false,
        requests_allowed_supported: current?.requests_allowed_supported ?? false,
        excluded_tags_supported: current?.excluded_tags_supported ?? false,
        max_profiles: current?.max_profiles ?? null,
      },
      current,
      { started: order, completed: order },
      confirmedBlock ? updated.id : undefined,
    ),
  );
}

/**
 * Creates a profile. profileContext makes the request as that profile rather
 * than the active one: Who's watching creates as the verified primary profile
 * without selecting it.
 */
export function createProfile(
  body: ProfileCreate,
  profileContext?: ProfileRequestContextSnapshot,
): Promise<Profile> {
  return v2("POST /api/v2/profiles", { body, profileContext }).then(profileFromV2);
}

export function verifyProfilePIN(profileId: string, pin: string): Promise<ProfileVerification> {
  return v2("POST /api/v2/profiles/{id}/verify-pin", { path: { id: profileId }, body: { pin } });
}

export function uploadProfileAvatar(
  id: string,
  file: File,
  profileContext?: ProfileRequestContextSnapshot,
): Promise<Profile> {
  return v2("PUT /api/v2/profiles/{id}/avatar", {
    path: { id },
    form: { avatar: file },
    profileContext,
  }).then(profileFromV2);
}

export async function listHouseholdSessions(): Promise<AdminSession[]> {
  const sessions = await v2("GET /api/v2/profiles/household/sessions");
  return sessions.items.map(sessionFromV2);
}

const HOUSEHOLD_SESSIONS_POLL_MS = 10_000;

export function useHouseholdSessions(enabled = true) {
  return useQuery({
    queryKey: profileKeys.householdSessions(),
    queryFn: listHouseholdSessions,
    enabled,
    staleTime: HOUSEHOLD_SESSIONS_POLL_MS,
    refetchInterval: HOUSEHOLD_SESSIONS_POLL_MS,
  });
}

export function useProfiles(options?: { enabled?: boolean; refetchOnWindowFocus?: boolean }) {
  const client = useQueryClient();
  const query = useQuery({
    queryKey: profileKeys.list(),
    queryFn: ({ signal }) => readHouseholdProfiles(client, signal),
    enabled: options?.enabled ?? true,
    refetchOnWindowFocus: options?.refetchOnWindowFocus ?? false,
  });

  return {
    ...query,
    data: query.data?.profiles ?? [],
    requestPolicy: query.data?.requestPolicy,
    avatarUploadEnabled: query.data?.avatar_upload_enabled ?? false,
    maxAdvisoryAgeSupported: query.data?.max_advisory_age_supported ?? false,
    requireAdvisoryAgeSupported: query.data?.require_advisory_age_supported ?? false,
    farmAvatarsSupported: query.data?.farm_avatars_supported ?? false,
    requestsAllowedSupported: query.data?.requests_allowed_supported ?? false,
    excludedTagsSupported: query.data?.excluded_tags_supported ?? false,
    maxProfiles: query.data?.max_profiles ?? null,
  };
}

/**
 * Writes that change a field of an existing profile are sent even offline, so
 * they fail at once with an error. Held until reconnect, one would replace
 * whatever another browser changed that field to in the meantime.
 */
const PROFILE_EDIT_NETWORK_MODE = "always";

export function useCreateProfile(profileContext?: ProfileRequestContextSnapshot) {
  const queryClient = useQueryClient();
  return useMutation({
    onMutate: captureSessionIdentity,
    mutationFn: (body: ProfileCreate) => createProfile(body, profileContext),
    onSuccess: (_profile, _body, session) => {
      if (!session || !isSessionIdentityCurrent(session)) return;
      toast.success(t("web.common.toast.profiles.created"));
      queryClient.invalidateQueries({ queryKey: profileKeys.list() });
    },
    onError: (err) => {
      toast.error(v2ErrorText(err, t("web.common.toast.profiles.saveFailed")));
    },
  });
}

export function useUpdateProfile() {
  const queryClient = useQueryClient();
  return useMutation({
    networkMode: PROFILE_EDIT_NETWORK_MODE,
    onMutate: () => ({
      session: captureSessionIdentity(),
      order: nextRequestPolicyOrder(queryClient),
    }),
    mutationFn: ({ id, body }: { id: string; body: ProfileUpdate }) =>
      v2("PATCH /api/v2/profiles/{id}", { path: { id }, body }).then(profileFromV2),
    onSuccess: (updatedProfile, { body }, save) => {
      if (!save || !isSessionIdentityCurrent(save.session)) return;
      cacheHouseholdProfile(
        queryClient,
        updatedProfile,
        save.order,
        body.requests_allowed === false,
      );
      toast.success(t("web.common.toast.profiles.updated"));
      queryClient.invalidateQueries({ queryKey: profileKeys.list() });
      // The edited profile may be the active one, whose request status and
      // own requests follow its block.
      if (body.requests_allowed !== undefined) {
        void invalidateRequestPolicy(queryClient);
      }
    },
    onError: (err) => {
      toast.error(v2ErrorText(err, t("web.common.toast.profiles.saveFailed")));
    },
  });
}

export function useUploadProfileAvatar(profileContext?: ProfileRequestContextSnapshot) {
  const queryClient = useQueryClient();
  return useMutation({
    networkMode: PROFILE_EDIT_NETWORK_MODE,
    onMutate: () => ({
      session: captureSessionIdentity(),
      order: nextRequestPolicyOrder(queryClient),
    }),
    mutationFn: ({ id, file }: { id: string; file: File }) =>
      uploadProfileAvatar(id, file, profileContext),
    onSuccess: (updatedProfile, _variables, save) => {
      if (!save || !isSessionIdentityCurrent(save.session)) return;
      cacheHouseholdProfile(queryClient, updatedProfile, save.order);
      toast.success(t("web.common.toast.profiles.avatarUpdated"));
      queryClient.invalidateQueries({ queryKey: profileKeys.list() });
    },
    onError: (err) => {
      toast.error(v2ErrorText(err, t("web.common.toast.profiles.avatarUploadFailed")));
    },
  });
}

export function useDeleteProfileAvatar() {
  const queryClient = useQueryClient();
  return useMutation({
    networkMode: PROFILE_EDIT_NETWORK_MODE,
    onMutate: captureSessionIdentity,
    // deleteProfileAvatar answers 204 and the editor wants the profile back.
    // Cache the removal before starting the follow-up read so cancellation
    // can only revert to a profile with the avatar already cleared.
    mutationFn: async (profile: Profile): Promise<Profile> => {
      const session = captureSessionIdentity();
      await v2("DELETE /api/v2/profiles/{id}/avatar", { path: { id: profile.id } });
      const avatar = { avatar: "", avatar_url: undefined, avatar_source: "none" } as const;
      const cleared = { ...profile, ...avatar };
      if (!isSessionIdentityCurrent(session)) return cleared;
      const key = profileKeys.list();
      cancelHouseholdProfileRead(queryClient);
      const cached = queryClient.setQueryData<ProfileList>(key, (current) => {
        if (!current) return;
        return {
          ...current,
          profiles: current.profiles.map((p) => (p.id === profile.id ? { ...p, ...avatar } : p)),
        };
      });
      const fallback = cached?.profiles.find((candidate) => candidate.id === profile.id) ?? cleared;
      try {
        const list = await queryClient.fetchQuery({
          queryKey: key,
          queryFn: ({ signal }) => readHouseholdProfiles(queryClient, signal),
          // Attempt the reread immediately so the editor can settle offline.
          networkMode: PROFILE_EDIT_NETWORK_MODE,
          staleTime: 0,
          retry: false,
        });
        return list.profiles.find((candidate) => candidate.id === profile.id) ?? fallback;
      } catch {
        return fallback;
      }
    },
    onSuccess: (_profile, _variables, session) => {
      if (!session || !isSessionIdentityCurrent(session)) return;
      toast.success(t("web.common.toast.profiles.avatarRemoved"));
      queryClient.invalidateQueries({ queryKey: profileKeys.list() });
    },
    onError: (err) => {
      toast.error(v2ErrorText(err, t("web.common.toast.profiles.avatarRemoveFailed")));
    },
  });
}

export function useDeleteProfile() {
  const queryClient = useQueryClient();
  return useMutation({
    // Sent even offline, so it fails at once. The confirm dialog closes on
    // click, so a delete held until reconnect would remove the profile and its
    // watch history later, with nothing on screen saying one is pending.
    networkMode: "always",
    mutationFn: (id: string) => v2("DELETE /api/v2/profiles/{id}", { path: { id } }),
    onSuccess: () => {
      toast.success(t("web.common.toast.profiles.deleted"));
      queryClient.invalidateQueries({ queryKey: profileKeys.list() });
    },
    onError: (err) => {
      toast.error(v2ErrorText(err, t("web.common.toast.profiles.deleteFailed")));
    },
  });
}
