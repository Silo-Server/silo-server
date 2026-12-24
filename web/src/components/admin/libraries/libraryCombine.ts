import { libraryCombineRefusal } from "@/api/v2/libraries";
import type { components } from "@/api/v2/schema";
import type { MessageKey, Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";

export type LibraryCombinePreview = components["schemas"]["LibraryCombinePreview"];
type Consequence = components["schemas"]["LibraryCombineConsequence"];

/** The library that stays and the one that is added to it. */
export interface LibraryCombinePair {
  targetId: number;
  sourceId: number;
}

/** The groups of the preview, in the order an admin should read them. */
export const COMBINE_GROUPS = ["access", "visibility", "removed", "kept", "review"] as const;
export type CombineGroup = (typeof COMBINE_GROUPS)[number];

const change = <K extends string>(key: K) => `web.admin.libraries.combine.change.${key}` as const;

/** Where each kind of consequence is shown, and its words. docs/libraries-api.md lists the kinds. */
const CONSEQUENCES: Readonly<Record<string, [CombineGroup, MessageKey]>> = {
  accounts_lose_access: ["access", change("accounts")],
  groups_lose_access: ["access", change("groups")],
  profiles_lose_access: ["access", change("profiles")],
  invitations_lose_access: ["access", change("invitations")],
  books_become_visible: ["visibility", change("booksShown")],
  books_become_hidden: ["visibility", change("booksHidden")],
  profiles_hide_library: ["visibility", change("profilesHide")],
  books_stay_hidden: ["visibility", change("booksStayHidden")],
  books_in_both: ["visibility", change("booksInBoth")],
  home_rows_removed: ["removed", change("homeRowsRemoved")],
  library_rows_removed: ["removed", change("rowsRemoved")],
  collections_removed: ["removed", change("collectionsRemoved")],
  providers_removed: ["removed", change("providersRemoved")],
  library_settings_removed: ["removed", change("librarySettings")],
  profile_settings_removed: ["removed", change("profileSettingsRemoved")],
  rules_widened: ["kept", change("rulesWidened")],
  home_rows_updated: ["kept", change("homeRowsUpdated")],
  library_rows_moved: ["kept", change("rowsMoved")],
  collections_moved: ["kept", change("collectionsMoved")],
  personal_collections_updated: ["kept", change("personalCollections")],
  providers_moved: ["kept", change("providersMoved")],
  profile_settings_moved: ["kept", change("profileSettingsMoved")],
  policies_to_review: ["review", change("policies")],
};

const SHOWN_BECAUSE: Readonly<Record<string, MessageKey>> = {
  format_switched_on: change("booksShownFormat"),
  library_disabled: change("booksShownDisabled"),
};

const SETTING_NAMES: Readonly<Record<string, MessageKey>> = {
  metadata_language: "web.admin.common.libraryEditor.metadata.language",
  auto_translate_metadata: "web.admin.common.libraryEditor.metadata.autoTranslate",
  realtime_monitoring: "web.admin.common.libraryEditor.monitoring.title",
  poster: "web.admin.common.libraryEditor.poster.label",
};

/** One consequence in words. A kind this version does not know shows its count. */
function consequenceText(t: Translate, preview: LibraryCombinePreview, consequence: Consequence) {
  const { type, reason, library, format, settings, count } = consequence;
  const known = CONSEQUENCES[type]?.[1] ?? change("unknown");
  const key = type === "books_become_visible" ? (SHOWN_BECAUSE[reason ?? ""] ?? known) : known;
  const names = { source: preview.source.name, target: preview.target.name };
  return t(key, {
    ...names,
    count,
    library: names[library ?? "source"],
    format: format ?? "",
    settings: joinList(
      (settings ?? []).map((name) => (SETTING_NAMES[name] ? t(SETTING_NAMES[name]) : name)),
    ),
  });
}

/** The preview's consequences in words, by group and in each group's order. */
export function combineConsequences(
  t: Translate,
  preview: LibraryCombinePreview,
): Record<CombineGroup, string[]> {
  const order = Object.keys(CONSEQUENCES);
  const rank = ({ type }: Consequence) =>
    type in CONSEQUENCES ? order.indexOf(type) : order.length;
  const groups: Record<CombineGroup, string[]> = {
    access: [],
    visibility: [],
    removed: [],
    kept: [],
    review: [],
  };
  for (const consequence of [...preview.consequences].sort((a, b) => rank(a) - rank(b))) {
    if (consequence.count <= 0) continue;
    const group = CONSEQUENCES[consequence.type]?.[0] ?? "review";
    groups[group].push(consequenceText(t, preview, consequence));
  }
  return groups;
}

const refused = <K extends string>(key: K) => `web.admin.libraries.combine.refused.${key}` as const;

const REFUSALS: Readonly<Record<string, MessageKey>> = {
  same_library: refused("sameLibrary"),
  not_a_books_library: refused("notBooks"),
  sqlite_user_store: refused("sqliteUserStore"),
  folders_overlap: refused("foldersOverlap"),
  library_scanning: refused("scanning"),
  library_refreshing: refused("refreshing"),
  library_deleting: refused("deleting"),
  library_combining: refused("combining"),
  preview_outdated: refused("outdated"),
};

/** Why the server refused, in words, or null when it failed for another reason. */
export function combineRefusalText(
  t: Translate,
  error: unknown,
  names: { source: string; target: string },
): string | null {
  const refusal = libraryCombineRefusal(error);
  const key = refusal ? REFUSALS[refusal.code] : undefined;
  return refusal && key ? t(key, { library: names[refusal.library] }) : null;
}
