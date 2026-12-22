import { t, type MessageKey } from "@/i18n";
import type {
  RestoreItem,
  RestoreReportItem,
  RestoreReportSetting,
  RestoreSet,
  RestoreSetting,
} from "@/api/v2/adminBackupRestore";

import {
  REASON_SENTENCES,
  chosenItems,
  chosenProfiles,
  counted,
  differingSettings,
  displayLabel,
  type SelectionKeys,
} from "./restoreModel";

export interface Caveat {
  key: string;
  /** The item's name, or for a profile its account's and its own joined as one label. */
  label: string;
  /** For a profile's caveat, the two names `label` joins, so each can be isolated. */
  profile?: { account: string; profile: string };
  text: string;
}

function libraryAccessDropped(count: number): string {
  return counted("web.admin.backups.restore.caveat.librariesDropped", count);
}

/** A setting's status in a preview or in a report. */
type SettingStatus = RestoreSetting["status"] | RestoreReportSetting["status"];

/**
 * What a restore leaves out or clears on a settings page, by setting status, in the order
 * shown; null for a status that needs no note. Typed over the contract's statuses, like
 * {@link REASON_SENTENCES}.
 */
const SETTING_NOTES: Record<SettingStatus, MessageKey | null> = {
  needs_another_key: "web.admin.backups.restore.caveat.otherKeySettings",
  cleared: "web.admin.backups.restore.caveat.credentialsCleared",
  unverified_backup: "web.admin.backups.restore.caveat.unverifiedSettings",
  kept_stricter: "web.admin.backups.restore.caveat.stricterSettings",
  managed_by_environment: "web.admin.backups.restore.caveat.environmentSettings",
  on_this_server: null,
  differs: null,
  restored: null,
};

type SettingWithStatus = { key: string; status: SettingStatus };

/** One sentence for each reason a page's settings are left out or cleared, with its count. */
function settingNotes(settings: readonly SettingWithStatus[]) {
  return (Object.keys(SETTING_NOTES) as SettingStatus[]).flatMap((status) => {
    const key = SETTING_NOTES[status];
    const count = settings.filter((setting) => setting.status === status).length;
    return key && count > 0 ? [{ status, text: counted(key, count) }] : [];
  });
}

/** Whether this build has words for every status, so the server's own text isn't needed. */
function knowsStatuses(settings: readonly SettingWithStatus[]): boolean {
  return settings.every((setting) => Object.hasOwn(SETTING_NOTES, setting.status));
}

/**
 * What a preview row says about an item, one sentence per line. A settings page's comes from
 * its settings, in the interface language; the server's text stands in for a status this build
 * doesn't know.
 */
export function itemExplanation(item: RestoreItem): string[] {
  const settings = item.settings ?? [];
  const notes = knowsStatuses(settings) ? settingNotes(settings) : [];
  if (notes.length > 0) return notes.map((note) => note.text);
  if (item.message) return [item.message];
  return item.reason ? [t(REASON_SENTENCES[item.reason])] : [];
}

/** What the report says happened to an item, one sentence per line, besides its error. */
export function reportExplanation(item: RestoreReportItem): string[] {
  const settings = item.settings ?? [];
  if (settings.length === 0 || !knowsStatuses(settings)) {
    // Another kind of item, a page left out because it changed, an older report, or a status
    // this build doesn't know: the server's own text. For the changed page it adds nothing to the reason.
    return [
      item.outcome === "left_out" && item.reason ? t(REASON_SENTENCES[item.reason]) : "",
      item.section === "settings" && item.reason === "changed_since_preview"
        ? ""
        : (item.message ?? ""),
      ...item.notes,
    ].filter(Boolean);
  }
  // Identifiers, so a plain comma: joinList has no separator at all in Simplified Chinese.
  const keysOf = (status: SettingStatus) =>
    settings
      .filter((setting) => setting.status === status)
      .map((setting) => setting.key)
      .join(", ");
  const restored = keysOf("restored");
  const lines = restored
    ? [t("web.admin.backups.restore.run.restoredKeys", { keys: restored })]
    : [];
  for (const { status, text } of settingNotes(settings)) {
    // The report has no settings table, so it names what was cleared.
    lines.push(
      status === "cleared"
        ? t("web.admin.backups.restore.run.clearedKeys", { keys: keysOf(status) })
        : text,
    );
  }
  return lines;
}

/**
 * Whether a settings page's settings are kept back for more than one reason. A status this
 * build doesn't know may be another reason, so it counts as one.
 */
export function hasMixedReasons(item: RestoreItem): boolean {
  const settings = item.settings ?? [];
  return !knowsStatuses(settings) || settingNotes(settings).length > 1;
}

/** What a chosen item leaves out or needs afterwards, for review's "Left out" list. */
export function restoreCaveats(set: RestoreSet, selection: SelectionKeys): Caveat[] {
  const caveats: Caveat[] = [];
  for (const entry of chosenItems(set, selection)) {
    const { item } = entry;
    const add = (suffix: string, text: string, profile?: Caveat["profile"]) =>
      caveats.push({
        key: `${entry.key}:${suffix}`,
        label: profile
          ? t("web.admin.backups.restore.caveat.profileLabel", profile)
          : displayLabel(item),
        ...(profile && { profile }),
        text,
      });
    if (item.reason === "other_version" || item.reason === "config_needs_another_key") {
      add("reason", t(REASON_SENTENCES[item.reason]));
    }
    if (item.missing_blobs.length > 0) {
      add(
        "files",
        counted("web.admin.backups.restore.caveat.filesMissing", item.missing_blobs.length),
      );
    }
    for (const { status, text } of settingNotes(item.settings ?? [])) add(status, text);
    const unknown = item.collection?.unknown_items ?? 0;
    if (unknown > 0) {
      add("unknown", counted("web.admin.backups.restore.caveat.unknownItems", unknown));
    }
    if (item.restart_required) {
      const keys = differingSettings(item)
        .filter((setting) => setting.restart_required)
        .map((setting) => setting.key);
      add(
        "restart",
        keys.length > 0
          ? t("web.admin.backups.restore.caveat.restartKeys", { keys: keys.join(", ") })
          : t("web.admin.backups.restore.caveat.restart"),
      );
    }
    const account = item.account;
    if (account) {
      if (account.admin && account.target === "new") {
        add("admin", t("web.admin.backups.restore.caveat.administrator"));
      }
      if (account.libraries_left_out > 0) {
        add("account-libraries", libraryAccessDropped(account.libraries_left_out));
      }
      const profiles = chosenProfiles(item, selection);
      const extra =
        profiles.filter((profile) => profile.target === "new").length - account.profile_room;
      if (extra > 0) {
        add(
          "room",
          counted("web.admin.backups.restore.caveat.noRoom", extra, {
            room: counted("web.admin.backups.restore.caveat.roomCount", account.profile_room),
          }),
        );
      }
      for (const profile of profiles) {
        const names = { account: item.label, profile: profile.name };
        if (profile.no_library_access) {
          add(
            `profile:${profile.id}:access`,
            t("web.admin.backups.restore.caveat.noLibraryAccess"),
            names,
          );
        } else if (profile.libraries_left_out > 0) {
          add(
            `profile:${profile.id}:libraries`,
            libraryAccessDropped(profile.libraries_left_out),
            names,
          );
        }
      }
    }
  }
  return caveats;
}
