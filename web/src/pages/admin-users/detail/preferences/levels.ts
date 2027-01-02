import type { AdminUserDeviceRow } from "@/api/v2/adminUserActivity";
import type {
  AdminSettingClientFamily,
  AdminSettingIdentity,
  AdminSettingScope,
  AdminUserSettingEntry,
} from "@/hooks/queries/admin/users";
import { t, type MessageKey, type Translate } from "@/i18n";
import {
  resolutionOrderFor,
  resolveInheritedValue,
  type InheritedValue,
} from "@/lib/inheritedSettingValue";
import { SETTING_DEFINITIONS, SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { settingDescription, settingLabel } from "@/lib/settingsText";
import { lacksSubtitleLanguage } from "@/lib/subtitleBehavior";
import { isSubtitleSettingUnused, withSubtitleSettingsInOrder } from "@/lib/subtitleSettings";

/**
 * The Preferences tab's "levels": the places a setting can be stored for an
 * account, in the order Silo resolves them. A profile's settings apply on
 * every device; a device, client family, library, or series under it can
 * replace them for that profile. Each level is exactly one storage identity,
 * so every edit, add, or removal on a level addresses one row.
 */

export type LevelKind = "account" | "profile" | "device" | "client" | "library" | "series";

export interface PreferenceLevel {
  /** Stable id, used as the `level` search param. */
  id: string;
  kind: LevelKind;
  /** The identity a new setting on this level is written at. */
  identity: AdminSettingIdentity;
  profileId?: string;
  /** The owning profile's name; "" for the account level. */
  profileName: string;
  /** The level's own name: "All devices", "Shield TV", "TV Shows library". */
  name: string;
  /** Settings stored at exactly this identity, in display order. */
  entries: AdminUserSettingEntry[];
  /** Device levels only. */
  device?: { id: string; platform: string; lastSeenAt: string | null };
}

export interface PreferenceLevelGroup {
  key: string;
  title: string;
  levels: PreferenceLevel[];
}

const FAMILY_ORDER: AdminSettingClientFamily[] = ["tv", "mobile", "tablet", "desktop", "web"];

/** The level id for one profile on one device; also used to link here. */
export function deviceLevelId(profileId: string, deviceId: string): string {
  return `device.${profileId}.${deviceId}`;
}

export function profileLevelId(profileId: string): string {
  return `profile.${profileId}`;
}

/** Manifest order, with the settings that choose a subtitle track in their shared order. */
const SETTING_ORDER = withSubtitleSettingsInOrder(
  Object.keys(SETTING_DEFINITIONS) as SettingKey[],
  (key) => key,
);
const SETTING_RANK = new Map<string, number>(SETTING_ORDER.map((key, index) => [key, index]));

function settingRank(key: string): number {
  return SETTING_RANK.get(key) ?? Number.MAX_SAFE_INTEGER;
}

function bySettingOrder(a: AdminUserSettingEntry, b: AdminUserSettingEntry): number {
  return settingRank(a.key) - settingRank(b.key) || a.key.localeCompare(b.key);
}

const CATEGORY_TITLES: Record<string, MessageKey> = {
  playback: "web.admin.users.detail.preferences.category.playback",
  player: "web.admin.users.detail.preferences.category.player",
  catalog: "web.admin.users.detail.preferences.category.catalog",
  appearance: "web.admin.users.detail.preferences.category.appearance",
  navigation: "web.admin.users.detail.preferences.category.navigation",
  search: "web.admin.users.detail.preferences.category.search",
  downloads: "web.admin.users.detail.preferences.category.downloads",
  nav: "web.admin.users.detail.preferences.category.nav",
  requests: "web.admin.users.detail.preferences.category.requests",
  watch_party: "web.admin.users.detail.preferences.category.watch_party",
};

/**
 * A setting category's heading: "playback" → "Playback", "watch_party" → "Watch Party".
 * A category this build has no message for gets its title-cased id.
 */
export function categoryTitle(category: string): string {
  const key = CATEGORY_TITLES[category];
  if (key) return t(key);
  return category
    .split(/[_\s]+/)
    .filter(Boolean)
    .map((word) => word.charAt(0).toUpperCase() + word.slice(1))
    .join(" ");
}

function bucket<K>(map: Map<K, AdminUserSettingEntry[]>, key: K, entry: AdminUserSettingEntry) {
  const list = map.get(key);
  if (list) list.push(entry);
  else map.set(key, [entry]);
}

interface ProfileRows {
  profile: AdminUserSettingEntry[];
  devices: Map<string, AdminUserSettingEntry[]>;
  clients: Map<AdminSettingClientFamily, AdminUserSettingEntry[]>;
  libraries: Map<number, AdminUserSettingEntry[]>;
  series: Map<string, AdminUserSettingEntry[]>;
}

function emptyProfileRows(): ProfileRows {
  return {
    profile: [],
    devices: new Map(),
    clients: new Map(),
    libraries: new Map(),
    series: new Map(),
  };
}

/**
 * Folds the account's stored settings into levels, one group per profile in
 * the account's profile order (a profile no longer listed but still holding
 * rows follows, named by its id). Under each profile: All devices, then each
 * device the profile has settings on or was seen with (account device order,
 * then unregistered ones), its client families, libraries, and series.
 * Account-scoped rows, if any exist, get their own level first.
 */
export function buildPreferenceLevels({
  entries,
  profiles,
  devices,
  libraryNames,
}: {
  entries: readonly AdminUserSettingEntry[];
  profiles: readonly { id: string; name: string }[];
  devices: readonly AdminUserDeviceRow[];
  libraryNames: ReadonlyMap<number, string>;
}): PreferenceLevelGroup[] {
  const account: AdminUserSettingEntry[] = [];
  const byProfile = new Map<string, ProfileRows>();
  const rowsFor = (profileId: string) => {
    let rows = byProfile.get(profileId);
    if (!rows) {
      rows = emptyProfileRows();
      byProfile.set(profileId, rows);
    }
    return rows;
  };
  for (const entry of entries) {
    if (entry.scope === "account") {
      account.push(entry);
      continue;
    }
    const rows = rowsFor(entry.profile_id ?? "");
    switch (entry.scope) {
      case "profile":
        rows.profile.push(entry);
        break;
      case "profile_device":
        bucket(rows.devices, entry.device_id ?? "", entry);
        break;
      case "profile_client":
        if (entry.client_family) bucket(rows.clients, entry.client_family, entry);
        break;
      case "profile_library":
        if (entry.library_id !== undefined) bucket(rows.libraries, entry.library_id, entry);
        break;
      case "profile_series":
        if (entry.series_id !== undefined) bucket(rows.series, entry.series_id, entry);
        break;
    }
  }

  const groups: PreferenceLevelGroup[] = [];
  if (account.length > 0) {
    groups.push({
      key: "account",
      title: t("web.admin.users.detail.preferences.levels.accountGroup"),
      levels: [
        {
          id: "account",
          kind: "account",
          identity: { scope: "account" },
          profileName: "",
          name: t("web.admin.users.detail.preferences.levels.accountWide"),
          entries: account.sort(bySettingOrder),
        },
      ],
    });
  }

  const listed = new Set(profiles.map((profile) => profile.id));
  const orphaned = [...byProfile.keys()].filter((id) => !listed.has(id)).sort();
  const ordered = [
    ...profiles,
    ...orphaned.map((id) => ({
      id,
      name: id || t("web.admin.users.detail.preferences.levels.unknownProfile"),
    })),
  ];

  for (const profile of ordered) {
    const rows = byProfile.get(profile.id) ?? emptyProfileRows();
    const base = { profileId: profile.id, profileName: profile.name };
    const levels: PreferenceLevel[] = [
      {
        ...base,
        id: profileLevelId(profile.id),
        kind: "profile",
        identity: { scope: "profile", profileId: profile.id },
        name: t("web.admin.users.detail.preferences.levels.allDevices"),
        entries: rows.profile.sort(bySettingOrder),
      },
    ];

    const deviceLevel = (
      deviceId: string,
      meta: { name: string; platform: string; lastSeenAt: string | null },
    ): PreferenceLevel => ({
      ...base,
      id: deviceLevelId(profile.id, deviceId),
      kind: "device",
      identity: { scope: "profile_device", profileId: profile.id, deviceId },
      name: meta.name,
      entries: (rows.devices.get(deviceId) ?? []).sort(bySettingOrder),
      device: { id: deviceId, platform: meta.platform, lastSeenAt: meta.lastSeenAt },
    });
    const registered = new Set<string>();
    for (const device of devices) {
      const seen = device.profiles.find((row) => row.profile_id === profile.id);
      if (!seen && !rows.devices.has(device.device_id)) continue;
      registered.add(device.device_id);
      levels.push(
        deviceLevel(device.device_id, {
          name: device.device_name || t("web.admin.users.detail.preferences.levels.unnamedDevice"),
          platform: device.device_platform,
          lastSeenAt: seen?.last_seen_at ?? device.last_seen_at ?? device.last_updated,
        }),
      );
    }
    for (const deviceId of [...rows.devices.keys()].sort()) {
      if (registered.has(deviceId)) continue;
      levels.push(
        deviceLevel(deviceId, {
          name: deviceId
            ? t("web.admin.users.detail.preferences.levels.deviceById", {
                id: deviceId.slice(0, 8),
              })
            : t("web.admin.users.detail.preferences.levels.unknownDevice"),
          platform: "",
          lastSeenAt: null,
        }),
      );
    }

    for (const family of FAMILY_ORDER) {
      const familyRows = rows.clients.get(family);
      if (!familyRows) continue;
      levels.push({
        ...base,
        id: `client.${profile.id}.${family}`,
        kind: "client",
        identity: { scope: "profile_client", profileId: profile.id, clientFamily: family },
        name: t("web.admin.users.detail.preferences.levels.clientApps", { family }),
        entries: familyRows.sort(bySettingOrder),
      });
    }

    const libraryName = (id: number) =>
      libraryNames.get(id) ||
      t("web.admin.users.detail.preferences.levels.libraryById", { id: id });
    for (const [libraryId, libraryRows] of [...rows.libraries].sort(([a], [b]) =>
      libraryName(a).localeCompare(libraryName(b)),
    )) {
      levels.push({
        ...base,
        id: `library.${profile.id}.${libraryId}`,
        kind: "library",
        identity: { scope: "profile_library", profileId: profile.id, libraryId },
        name: t("web.admin.users.detail.preferences.levels.library", {
          library: libraryName(libraryId),
        }),
        entries: libraryRows.sort(bySettingOrder),
      });
    }

    for (const [seriesId, seriesRows] of [...rows.series].sort(([a], [b]) => a.localeCompare(b))) {
      levels.push({
        ...base,
        id: `series.${profile.id}.${seriesId}`,
        kind: "series",
        identity: { scope: "profile_series", profileId: profile.id, seriesId },
        name: t("web.admin.users.detail.preferences.levels.series", { id: seriesId }),
        entries: seriesRows.sort(bySettingOrder),
      });
    }

    groups.push({
      key: `profile.${profile.id}`,
      title: t("web.admin.users.detail.preferences.levels.profileGroup", { profile: profile.name }),
      levels,
    });
  }
  return groups;
}

/** The storage identity of one stored row; every mutation on a row uses it. */
export function identityOf(entry: AdminUserSettingEntry): AdminSettingIdentity {
  return {
    scope: entry.scope,
    profileId: entry.profile_id,
    clientFamily: entry.client_family,
    deviceId: entry.device_id,
    libraryId: entry.library_id,
    seriesId: entry.series_id,
  };
}

/**
 * What a setting on a level replaces: for a device, client, library, or series
 * level, the profile's own stored value; otherwise (or when the profile has
 * none) the app default. `raw` is that value in the string form the controls
 * edit, so writing it as a new setting's start changes nothing.
 */
export type ReplacedValue = InheritedValue;

const LEVEL_SCOPE: Record<LevelKind, AdminSettingScope> = {
  account: "account",
  profile: "profile",
  device: "profile_device",
  client: "profile_client",
  library: "profile_library",
  series: "profile_series",
};

/**
 * Walks the setting's resolution order below this level's scope: the first
 * layer the page can name (the profile's own value, else the app default) is
 * what the level replaces. A context-dependent layer on the way that holds a
 * value for this key marks the result as varying.
 */
export function replacedValue(
  level: PreferenceLevel,
  key: string,
  profileEntries: readonly AdminUserSettingEntry[],
  profileAllEntries: readonly AdminUserSettingEntry[] = profileEntries,
): ReplacedValue {
  const order = resolutionOrderFor(key);
  const at = order.indexOf(LEVEL_SCOPE[level.kind]);
  return resolveInheritedValue({
    key,
    scopes: at >= 0 ? order.slice(at + 1) : ["profile", "default"],
    profileName: level.kind === "profile" || level.kind === "account" ? null : level.profileName,
    profileEntries,
    profileAllEntries,
  });
}

/**
 * Every value [key] may have on this level: its own, or else the inherited one
 * and those stored between the two, which the page can't tell apart.
 */
function possibleValues(
  level: PreferenceLevel,
  key: SettingKey,
  profileEntries: readonly AdminUserSettingEntry[],
  profileAllEntries: readonly AdminUserSettingEntry[],
): string[] {
  const storedHere = level.entries.find((entry) => entry.key === key);
  if (storedHere) return [storedHere.value];
  const order = resolutionOrderFor(key);
  const between = order.slice(order.indexOf(LEVEL_SCOPE[level.kind]) + 1, order.indexOf("profile"));
  return [
    replacedValue(level, key, profileEntries, profileAllEntries).raw,
    ...profileAllEntries
      .filter((entry) => entry.key === key && between.includes(entry.scope))
      .map((entry) => entry.value),
  ];
}

/** Whether [holds] is true for every behavior and preferred language this level may have. */
function alwaysHolds(
  level: PreferenceLevel,
  profileEntries: readonly AdminUserSettingEntry[],
  profileAllEntries: readonly AdminUserSettingEntry[],
  holds: (mode: string, language: string) => boolean,
): boolean {
  const valuesOf = (key: SettingKey) =>
    possibleValues(level, key, profileEntries, profileAllEntries);
  const languages = valuesOf(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE);
  return valuesOf(SETTING_KEYS.PLAYBACK_SUBTITLE_MODE).every((mode) =>
    languages.every((language) => holds(mode, language)),
  );
}

/**
 * Whether a level needs a preferred subtitle language and has none. False when
 * the page can't know: a device's own language or Off can apply instead of an
 * inherited value, and a series can store a track that plays without a language.
 */
export function levelLacksSubtitleLanguage(
  level: PreferenceLevel,
  profileEntries: readonly AdminUserSettingEntry[],
  profileAllEntries: readonly AdminUserSettingEntry[],
): boolean {
  return (
    level.kind !== "series" &&
    alwaysHolds(level, profileEntries, profileAllEntries, lacksSubtitleLanguage)
  );
}

/** The `scope` select value of a varying layer ("appFamily" for an app family). */
function variesScope(orVaries: NonNullable<ReplacedValue["orVaries"]>): string {
  return orVaries === "app family" ? "appFamily" : orVaries;
}

/** "Replaces Main: English", "Replaces app default: Off". */
export function replacesText(replaced: ReplacedValue): string {
  const scope = replaced.orVaries ? variesScope(replaced.orVaries) : undefined;
  if (replaced.profileName !== null) {
    const values = { profile: replaced.profileName, value: replaced.display ?? replaced.raw };
    return scope
      ? t("web.admin.users.detail.preferences.replaces.profileOrVaries", { ...values, scope })
      : t("web.admin.users.detail.preferences.replaces.profile", values);
  }
  if (replaced.display === null) {
    return scope
      ? t("web.admin.users.detail.preferences.replaces.appDefaultOrVaries", { scope })
      : t("web.admin.users.detail.preferences.replaces.appDefault");
  }
  const value = replaced.display;
  return scope
    ? t("web.admin.users.detail.preferences.replaces.appDefaultValueOrVaries", { value, scope })
    : t("web.admin.users.detail.preferences.replaces.appDefaultValue", { value });
}

/** The short form the add picker shows: "Main: English", "App default: Off". */
export function replacedShort(replaced: ReplacedValue): string {
  const scope = replaced.orVaries ? variesScope(replaced.orVaries) : undefined;
  if (replaced.profileName !== null) {
    const values = { profile: replaced.profileName, value: replaced.display ?? replaced.raw };
    return scope
      ? t("web.admin.users.detail.preferences.short.profileOrVaries", { ...values, scope })
      : t("web.admin.users.detail.preferences.short.profile", values);
  }
  if (replaced.display === null) {
    return scope
      ? t("web.admin.users.detail.preferences.short.appDefaultOrVaries", { scope })
      : t("web.admin.users.detail.preferences.short.appDefault");
  }
  const value = replaced.display;
  return scope
    ? t("web.admin.users.detail.preferences.short.appDefaultValueOrVaries", { value, scope })
    : t("web.admin.users.detail.preferences.short.appDefaultValue", { value });
}

/**
 * Whether nothing on this level would use the subtitle setting [key]. A level
 * may inherit from others the page can't tell apart (a series from any library),
 * so the setting counts as unused only if that holds for every one of them.
 */
export function isUnusedSubtitleSetting(
  key: string,
  level: PreferenceLevel,
  profileEntries: readonly AdminUserSettingEntry[],
  profileAllEntries: readonly AdminUserSettingEntry[] = profileEntries,
): boolean {
  return alwaysHolds(level, profileEntries, profileAllEntries, (mode, language) =>
    isSubtitleSettingUnused(key, { mode, language }),
  );
}

export interface AddableSetting {
  key: string;
  label: string;
  description: string;
  category: string;
  /** Already stored on this level; listed but not selectable. */
  setHere: boolean;
  /** Would do nothing on this level; listed but not selectable. */
  unused: boolean;
  replaced: ReplacedValue;
}

export interface AddableCategory {
  category: string;
  settings: AddableSetting[];
}

/**
 * Settings a level can hold, by category in display order: remote,
 * non-deprecated definitions whose scopes include the level's scope.
 */
export function addableSettings(
  level: PreferenceLevel,
  profileEntries: readonly AdminUserSettingEntry[],
  profileAllEntries: readonly AdminUserSettingEntry[] = profileEntries,
): AddableCategory[] {
  const scope = LEVEL_SCOPE[level.kind];
  const stored = new Set(level.entries.map((entry) => entry.key));
  const categories = new Map<string, AddableSetting[]>();
  for (const key of SETTING_ORDER) {
    const definition = SETTING_DEFINITIONS[key];
    if (
      definition.persistence !== "remote" ||
      definition.deprecated ||
      !definition.scopes.includes(scope)
    ) {
      continue;
    }
    const category = categoryTitle(definition.category);
    const list = categories.get(category) ?? [];
    list.push({
      key,
      label: settingLabel(definition),
      description: settingDescription(definition),
      category,
      setHere: stored.has(key),
      unused: isUnusedSubtitleSetting(key, level, profileEntries, profileAllEntries),
      replaced: replacedValue(level, key, profileEntries, profileAllEntries),
    });
    categories.set(category, list);
  }
  return [...categories].map(([category, settings]) => ({ category, settings }));
}

/** Where a level's settings apply, for sentences: "on Shield TV", "in TV Shows library". */
export function levelPlace(level: PreferenceLevel, translate: Translate): string {
  switch (level.kind) {
    case "account":
      return translate("web.admin.users.detail.preferences.place.account");
    case "profile":
      return translate("web.admin.users.detail.preferences.place.profile", {
        profile: level.profileName,
      });
    case "device":
      return translate("web.admin.users.detail.preferences.place.device", { device: level.name });
    case "client":
      return translate("web.admin.users.detail.preferences.place.client", {
        profile: level.profileName,
        apps: level.name,
      });
    case "library":
      return translate("web.admin.users.detail.preferences.place.library", { library: level.name });
    case "series":
      return translate("web.admin.users.detail.preferences.place.series");
  }
}
