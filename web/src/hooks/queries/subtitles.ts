import {
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
  type QueryFilters,
} from "@tanstack/react-query";
import { toast } from "sonner";
import { t } from "@/i18n";

import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
} from "@/api/client";
import { readableErrorText, v2 } from "@/api/v2/request";
import type { PrePlaySubtitleSelection } from "@/player/types";
import { derivePersistedSubtitleMode } from "@/player/utils/subtitleMode";
import type {
  DownloadedSubtitle,
  SubtitleDownloadRequest,
  SubtitleLanguageDetection,
  SubtitleSearchRequest,
  SubtitleSearchResponse,
  SubtitleUploadRequest,
  WatchDetail,
} from "@/api/types";

import { isTitlePageRecapKey, itemKeys, settingsKeys, subtitleKeys } from "./keys";
import { settingWriteOptions, toastSettingWriteError } from "./settingWriteOffline";
import { invalidateItemDetails, runOrderedPreferenceWrite } from "./trackPreferences";
import { canonicalLanguageWireValue } from "@/lib/languageNames";
import { UNTAGGED_SUBTITLE_LANGUAGE } from "@/player/utils/subtitleSort";

interface DownloadSubtitleResponse {
  subtitle: DownloadedSubtitle;
}

async function fetchDownloadedSubtitles(
  mediaFileId: number,
  options?: RequestInit,
): Promise<DownloadedSubtitle[]> {
  const response = await v2("GET /api/v2/subtitles/{media_file_id}", {
    path: { media_file_id: String(mediaFileId) },
    signal: options?.signal ?? undefined,
  });
  // The existing track selector still consumes numeric database IDs. Reject
  // unrepresentable IDs until that remaining player model moves to strings.
  return response.subtitles.map((subtitle) => {
    const id = Number(subtitle.id);
    const fileId = Number(subtitle.media_file_id);
    if (!Number.isSafeInteger(id) || id <= 0 || !Number.isSafeInteger(fileId) || fileId <= 0) {
      throw new Error(t("web.common.subtitles.unsupportedIdentifier"));
    }
    return { ...subtitle, id, media_file_id: fileId };
  });
}

export async function searchSubtitles(
  request: SubtitleSearchRequest,
  options?: RequestInit,
): Promise<SubtitleSearchResponse> {
  const languages = request.languages
    .map(canonicalLanguageWireValue)
    .filter((v): v is string => Boolean(v));
  return v2("POST /api/v2/subtitles/search", {
    body: { media_file_id: String(request.media_file_id), languages },
    signal: options?.signal ?? undefined,
  });
}

export async function downloadSubtitle(
  request: SubtitleDownloadRequest,
  options?: RequestInit,
): Promise<DownloadSubtitleResponse> {
  const snapshot = captureProfileRequestContext();
  if (!snapshot) throw new StaleApiRequestContextError();
  const response = await v2("POST /api/v2/subtitles/download", {
    body: {
      media_file_id: String(request.media_file_id),
      provider: request.provider,
      subtitle_id: request.subtitle_id,
      language: canonicalLanguageWireValue(request.language) ?? request.language,
      release_name: request.release_name,
      score: request.score,
      hearing_impaired: request.hearing_impaired,
    },
    signal: options?.signal ?? undefined,
    profileContext: snapshot,
    retryAuthentication: false,
  });
  if (!isCapturedProfileAuthorityActive(snapshot)) throw new StaleApiRequestContextError();
  const id = Number(response.subtitle.id);
  const fileId = Number(response.subtitle.media_file_id);
  if (
    !Number.isSafeInteger(id) ||
    id <= 0 ||
    String(id) !== response.subtitle.id ||
    fileId !== request.media_file_id ||
    String(fileId) !== response.subtitle.media_file_id
  ) {
    throw new Error(t("web.common.subtitles.unsupportedIdentifier"));
  }
  return { subtitle: { ...response.subtitle, id, media_file_id: fileId } };
}

export async function uploadSubtitle(
  request: SubtitleUploadRequest,
  options?: RequestInit,
): Promise<DownloadSubtitleResponse> {
  const snapshot = captureProfileRequestContext();
  if (!snapshot) throw new StaleApiRequestContextError();
  const response = await v2("POST /api/v2/subtitles/upload", {
    form: {
      media_file_id: String(request.media_file_id),
      file: request.file,
      language: request.language,
      language_override: request.language_override ? "true" : "false",
      release_name: request.release_name,
      hearing_impaired: request.hearing_impaired ? "true" : "false",
    },
    signal: options?.signal ?? undefined,
    profileContext: snapshot,
    retryAuthentication: false,
  });
  if (!isCapturedProfileAuthorityActive(snapshot)) throw new StaleApiRequestContextError();
  const id = Number(response.subtitle.id),
    fileId = Number(response.subtitle.media_file_id);
  if (
    !Number.isSafeInteger(id) ||
    id <= 0 ||
    String(id) !== response.subtitle.id ||
    fileId !== request.media_file_id ||
    String(fileId) !== response.subtitle.media_file_id
  )
    throw new Error(t("web.common.subtitles.unsupportedIdentifier"));
  return { subtitle: { ...response.subtitle, id, media_file_id: fileId } };
}

export async function detectSubtitleLanguage(
  file: File,
  language?: string,
  options?: RequestInit,
): Promise<SubtitleLanguageDetection> {
  const snapshot = captureProfileRequestContext();
  if (!snapshot) throw new StaleApiRequestContextError();
  const result = await v2("POST /api/v2/subtitles/detect-language", {
    form: { file, language },
    signal: options?.signal ?? undefined,
    profileContext: snapshot,
  });
  if (!isCapturedProfileAuthorityActive(snapshot)) throw new StaleApiRequestContextError();
  return result;
}

export function useDownloadedSubtitles(mediaFileId: number | undefined) {
  return useQuery({
    queryKey: mediaFileId != null ? subtitleKeys.downloaded(mediaFileId) : subtitleKeys.all,
    queryFn: () => fetchDownloadedSubtitles(mediaFileId!),
    enabled: mediaFileId != null,
  });
}

/**
 * Whether this server can search online subtitle providers. Callers should hide
 * online search only when the server explicitly answers `enabled: false`; an
 * unresolved or failed probe (e.g. an older server) fails open.
 */
export function useSubtitleProviderStatus() {
  return useQuery({
    queryKey: subtitleKeys.providerStatus(),
    queryFn: () => v2("GET /api/v2/subtitles/providers/status"),
  });
}

async function refreshSubtitlePreference(client: QueryClient, prefId: string) {
  const watch: QueryFilters = {
    queryKey: [...itemKeys.all, "watchDetail"],
    predicate: ({ state }) => {
      const detail = state.data as WatchDetail | undefined;
      return !detail || detail.content_id === prefId || detail.series_id === prefId;
    },
  };
  // Play starts from cached data even during a refetch. Discard prefetches,
  // but keep a mounted player's data while refreshing it. A first read can
  // predate the save and would otherwise be reused by invalidateQueries.
  client.removeQueries({ ...watch, type: "inactive" });
  await client.cancelQueries(watch);
  await Promise.all([client.invalidateQueries(watch), invalidateItemDetails(client)]);
}

/**
 * Clears the persisted subtitle override (saved when a track is manually
 * selected during playback) so profile-level auto selection applies again.
 * Keyed by the movie's content ID or the episode's series ID.
 *
 * A manual selection writes two stores: the specialized per-series row holding
 * the concrete track, and the canonical language/mode settings at
 * profile_series. The server's DELETE clears both in one transaction, so a
 * reset either fully happens or reports that it did not.
 */
export function useDeleteSubtitlePreference() {
  const queryClient = useQueryClient();

  return useMutation({
    ...settingWriteOptions,
    mutationFn: (prefId: string) =>
      runOrderedPreferenceWrite("subtitle", prefId, (profileContext) =>
        v2("DELETE /api/v2/subtitle-prefs/{series_id}", {
          path: { series_id: prefId },
          profileContext,
        }),
      ),
    // Not awaited: the write has landed, and a caller waiting on mutateAsync
    // to learn that should not also wait for these refetches.
    onSuccess: (_, prefId) => {
      void refreshSubtitlePreference(queryClient, prefId);
      // The player and the settings screens read these keys through the
      // effective endpoint, so the cleared rows have to leave that cache too.
      void queryClient.invalidateQueries({ queryKey: [...settingsKeys.all, "values"] });
    },
    onError: (err) => {
      toastSettingWriteError(err, t("web.common.toast.subtitles.resetPreferenceFailed"));
    },
  });
}

interface SetSubtitlePreferenceInput {
  /** Movie content ID or episode series ID (preferences are series-scoped). */
  prefId: string;
  /** The chosen track, or null to persist "subtitles off". */
  selection: PrePlaySubtitleSelection | null;
}

/**
 * Persists a pre-play subtitle choice as the item's override — the same
 * "always play this track" (or "off") preference a manual in-player
 * selection saves — so the choice sticks across visits and sessions.
 */
export function useSetSubtitlePreference() {
  const queryClient = useQueryClient();

  return useMutation({
    ...settingWriteOptions,
    mutationFn: ({ prefId, selection }: SetSubtitlePreferenceInput) => {
      // The picker's "unknown" is no language: the preference saves none, and
      // the signature leaves it empty as playback inventory does. The server
      // checks and canonicalizes every other value.
      const language =
        selection?.language === UNTAGGED_SUBTITLE_LANGUAGE ? "" : (selection?.language ?? "");
      return runOrderedPreferenceWrite("subtitle", prefId, (profileContext) =>
        v2("PUT /api/v2/subtitle-prefs/{series_id}", {
          path: { series_id: prefId },
          profileContext,
          body: {
            subtitle_language: language,
            // -1 is the "no track" sentinel the contract admits for "off".
            subtitle_track_index: selection?.track_index ?? -1,
            subtitle_mode: derivePersistedSubtitleMode(
              selection ? (selection.track_index ?? -1) : null,
            ),
            // The contract spells "no signature" as an absent member, not null.
            track_signature: selection
              ? {
                  source: selection.source,
                  language,
                  codec: selection.codec,
                  label: selection.label,
                  forced: selection.forced,
                  hearing_impaired: selection.hearing_impaired,
                }
              : undefined,
            // show_forced_subtitles is left out so the series keeps following
            // the profile's "Show forced subtitles" toggle.
          },
        }),
      );
    },
    // Not awaited, as in useDeleteSubtitlePreference.
    onSuccess: (_, { prefId }) => {
      void refreshSubtitlePreference(queryClient, prefId);
    },
    onError: (err) => {
      toastSettingWriteError(err, t("web.common.toast.subtitles.savePreferenceFailed"));
    },
  });
}

async function refreshAddedSubtitle(client: QueryClient, fileId: number) {
  // A title page can name a series or leave the file to the server. Cancel
  // even a first read that started before the new track was available.
  const recaps: QueryFilters = { predicate: ({ queryKey }) => isTitlePageRecapKey(queryKey) };
  await client.cancelQueries(recaps);
  void client.invalidateQueries(recaps);
  await client.invalidateQueries({ queryKey: subtitleKeys.downloaded(fileId) });
}

export function useDownloadSubtitle() {
  const queryClient = useQueryClient();

  return useMutation({
    mutationFn: (request: SubtitleDownloadRequest) => downloadSubtitle(request),
    retry: false,
    networkMode: "always",
    onSuccess: (_response, request) => {
      toast.success(t("web.common.toast.subtitles.downloaded"));
      return refreshAddedSubtitle(queryClient, request.media_file_id);
    },
    onError: (err) => {
      if (!(err instanceof StaleApiRequestContextError))
        toast.error(readableErrorText(err, t("web.common.toast.subtitles.downloadFailed")));
    },
  });
}

export function useUploadSubtitle() {
  const queryClient = useQueryClient();

  return useMutation({
    mutationFn: (request: SubtitleUploadRequest) => uploadSubtitle(request),
    retry: false,
    networkMode: "always",
    onSuccess: (_response, request) => {
      toast.success(t("web.common.toast.subtitles.uploaded"));
      return refreshAddedSubtitle(queryClient, request.media_file_id);
    },
    onError: (err) => {
      if (!(err instanceof StaleApiRequestContextError))
        toast.error(readableErrorText(err, t("web.common.toast.subtitles.uploadFailed")));
    },
  });
}
