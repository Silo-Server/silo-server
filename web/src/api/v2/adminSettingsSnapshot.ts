import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { adminKeys } from "@/hooks/queries/keys";
import { v2, V2ProblemError } from "./request";
import { t } from "@/i18n";

export type SettingsValues = Record<string, string>;
export type SettingsBaseline = { etag: string; profileContext: ProfileRequestContextSnapshot };
export type ChatGPTSettingsChange = {
  beforeETag: string;
  afterETag: string;
  firstConnection?: boolean;
  settingsSnapshot?: SettingsValues;
};
const baselines = new WeakMap<SettingsValues, SettingsBaseline>();
export function adminSettingsKey(context: ProfileRequestContextSnapshot) {
  return [
    ...adminKeys.serverSettings(),
    context.serverOrigin,
    context.authContextVersion,
    context.profileId,
  ] as const;
}
export async function readAdminSettings(
  profileContext: ProfileRequestContextSnapshot,
): Promise<SettingsValues> {
  if (!isCapturedProfileAuthorityActive(profileContext)) throw new StaleApiRequestContextError();
  let etag = "";
  const values = await v2("GET /api/v2/admin/settings/effective", {
    profileContext,
    onResponse: (response) => {
      etag = response.headers.get("ETag") ?? "";
    },
  });
  if (!isCapturedProfileAuthorityActive(profileContext)) throw new StaleApiRequestContextError();
  if (!etag || etag === "*" || etag.startsWith("W/"))
    throw new Error("Settings response is missing its version.");
  baselines.set(values, { etag, profileContext });
  return values;
}
export function captureSettingsBaseline(values: SettingsValues | undefined): SettingsBaseline {
  const baseline = values && baselines.get(values);
  if (!baseline) throw new Error(t("web.admin.settings.hooks.settings.reloadBeforeSaving"));
  if (!isCapturedProfileAuthorityActive(baseline.profileContext) || !captureProfileRequestContext())
    throw new StaleApiRequestContextError();
  return baseline;
}

/**
 * Whether a settings save was refused because the settings changed after the
 * page read them (412 on `PUT /api/v2/admin/settings`).
 */
export function isSettingsSaveConflict(error: unknown): boolean {
  return (
    error instanceof V2ProblemError &&
    error.status === 412 &&
    error.operationId === "PUT /api/v2/admin/settings"
  );
}
