import {
  MARKER_LAZY_PLAYBACK_KEY,
  MARKER_MODE_KEY,
} from "@/pages/admin-settings/useMarkerSourceDraft";

import { AI_FEATURES, AI_JOBS } from "./aiJobs";

export const NAME_KEY = "branding.server_name";
export const ADDRESS_KEY = "server.public_url";
export const JELLYFIN_KEY = "jellyfin_compat.enabled";
export const JELLYFIN_WEB_KEY = "jellyfin_compat.web_enabled";
export const PUSH_KEYS = [
  "notifications.apple_push_delivery_enabled",
  "notifications.android_push_delivery_enabled",
] as const;
export const FOUR_K_KEY = "allow_4k_transcode";
export const DOWNLOADS_KEY = "download.enabled";
/** Whether downloads can be converted for the device, or are always the original file. */
export const DOWNLOAD_COPIES_KEY = "download.transcode_enabled";
export const AUTH_MODE_KEY = "ai.auth_mode";

/** Every setting the questions after Media can change; they are saved together. */
export const QUESTION_KEYS = [
  NAME_KEY,
  ADDRESS_KEY,
  MARKER_MODE_KEY,
  MARKER_LAZY_PLAYBACK_KEY,
  "markers.online_storage",
  FOUR_K_KEY,
  DOWNLOADS_KEY,
  DOWNLOAD_COPIES_KEY,
  JELLYFIN_KEY,
  JELLYFIN_WEB_KEY,
  ...PUSH_KEYS,
  AUTH_MODE_KEY,
  ...Object.values(AI_JOBS).flatMap((job) => [job.providerKey, job.modelKey]),
  ...AI_FEATURES.flatMap((feature) => [feature.key, ...Object.keys(feature.with ?? {})]),
];
