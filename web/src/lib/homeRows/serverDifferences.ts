import { queryDefinitionFromSectionConfig } from "@/api/types";
import { numberText, t, type MessageKey } from "@/i18n";
import { homeRowTitle } from "@/lib/sectionTitle";
import { FILTER_SECTION_TYPES, holdsCollections } from "@/lib/sectionTypes";
import { describeRow, ruleSortSummary, type DescribeContext } from "./describe";
import {
  libraryChoiceOf,
  libraryNames,
  OLDER_INCLUDE_KEYS,
  sameLibraryChoice,
  type ChoiceLibrary,
} from "./libraryChoice";
import {
  CADENCES,
  LIST_ORDERS,
  listOrderValue,
  MEDIA_TYPES,
  NUMBER_DEFAULTS,
  spotlightRotates,
} from "./paramFields";
import { stableJson } from "./stableJson";
import type { HomeRow, RowLibraries } from "./types";
import { variantFamily, variantOf, variantOption } from "./variants";

type Config = Record<string, unknown>;

/** One setting of a locked row that unlocking changes, in plain words. */
export interface ServerDifference {
  key: string;
  label: string;
  /** The profile's value; absent when only the change itself can be told. */
  before?: string;
  after: string;
}

const QUERY_KEYS = [
  "query_definition",
  "media_scope",
  "match",
  "groups",
  "sort",
  "order",
  "limit",
  "library_ids",
];

const NUMBER_LABELS: Record<keyof typeof NUMBER_DEFAULTS, MessageKey> = {
  lookback_days: "web.home.addRow.params.lookBack",
  max_minutes: "web.home.addRow.params.maxMinutes",
  milestone_years: "web.home.addRow.params.milestone",
};

const NUMBER_KEYS: Partial<Record<string, keyof typeof NUMBER_DEFAULTS>> = {
  returning_shows: "lookback_days",
  short_watches: "max_minutes",
  anniversaries: "milestone_years",
};

/** The values of a config's keys, with ones that say nothing left out. */
function valuesOf(config: Config, keep: (key: string) => boolean): string {
  return stableJson(
    Object.fromEntries(
      Object.entries(config).filter(
        ([key, value]) =>
          keep(key) &&
          value !== undefined &&
          value !== null &&
          value !== "" &&
          !(Array.isArray(value) && value.length === 0),
      ),
    ),
  );
}

function labelIn(
  options: ReadonlyArray<{ value: string; label: MessageKey }>,
  value: unknown,
  fallback: string,
): string {
  const label =
    options.find((option) => option.value === value) ??
    options.find((option) => option.value === fallback);
  return label ? t(label.label) : t("web.home.rowLock.diff.custom");
}

function textValue(value: unknown): string {
  return typeof value === "string" && value.trim() ? value : t("web.home.rowLock.diff.notSet");
}

function librariesText(config: Config, libraries: readonly ChoiceLibrary[]): string {
  const { mode, library_ids } = libraryChoiceOf(config);
  const picked = libraries.filter((library) => library_ids.includes(library.id));
  if (mode === "all" || picked.length === 0) return t("web.home.addRow.params.allLibraries");
  return t(
    mode === "only"
      ? "web.home.rows.describe.librariesOnly"
      : "web.home.rows.describe.librariesExcept",
    { libraries: libraryNames(picked) },
  );
}

/** The options of one kind of row, as Edit row names them: which keys, and how a config reads. */
interface OptionLine {
  label: string;
  keys: readonly string[];
  read(config: Config): string;
}

function optionLines(sectionType: string): OptionLine[] {
  const lines: OptionLine[] = [];
  const family = variantFamily(sectionType);
  if (family) {
    lines.push({
      label: t(family.control),
      keys: family.keys,
      read: (config) => {
        const preset = variantOf(sectionType, config);
        const option = preset ? variantOption(sectionType, preset) : undefined;
        return option ? t(option.label) : t("web.home.rowLock.diff.custom");
      },
    });
  }
  const numberKey = NUMBER_KEYS[sectionType];
  if (numberKey) {
    lines.push({
      label: t(NUMBER_LABELS[numberKey]),
      keys: [numberKey],
      read: (config) => {
        const value = config[numberKey];
        return numberText(typeof value === "number" ? value : NUMBER_DEFAULTS[numberKey]);
      },
    });
  }
  if (sectionType === "watchlist" || sectionType === "favorites") {
    lines.push(
      {
        label: t("web.home.addRow.params.mediaType"),
        keys: ["filter_type"],
        read: (config) => labelIn(MEDIA_TYPES, config.filter_type, "all"),
      },
      {
        label: t("web.home.addRow.order"),
        keys: ["sort", "order"],
        read: (config) => labelIn(LIST_ORDERS, listOrderValue(config), "default"),
      },
    );
  }
  if (sectionType === "trending_discover") {
    lines.push({
      label: t("web.home.addRow.params.mediaType"),
      keys: ["filter_type"],
      read: (config) => labelIn(MEDIA_TYPES, config.filter_type, "all"),
    });
  }
  if (sectionType === "taste_match") {
    lines.push({
      label: t("web.home.addRow.params.genre"),
      keys: ["genre"],
      read: (config) => textValue(config.genre),
    });
  }
  if (sectionType === "editorial_spotlight") {
    lines.push(
      {
        label: t("web.home.addRow.params.howOften"),
        keys: ["auto_rotate", "rotation_cadence"],
        read: (config) =>
          spotlightRotates(config)
            ? labelIn(CADENCES, config.rotation_cadence, "weekly")
            : t("web.home.rowLock.diff.notSet"),
      },
      {
        label: t("web.home.addRow.params.subject"),
        keys: ["subject"],
        read: (config) =>
          spotlightRotates(config) ? t("web.home.rowLock.diff.notSet") : textValue(config.subject),
      },
    );
  }
  return lines;
}

function configDifferences(
  row: HomeRow,
  server: HomeRow,
  context: DescribeContext,
  libraries: readonly ChoiceLibrary[],
): ServerDifference[] {
  const lines: ServerDifference[] = [];
  const seen = new Set<string>();
  // A setting whose two values read the same is left to "Other options".
  let unexplained = false;

  const add = (key: string, label: string, before: string, after: string) => {
    if (before !== after) lines.push({ key, label, before, after });
    return before !== after;
  };

  for (const option of optionLines(row.sectionType)) {
    const before = option.read(row.config);
    const shown = add(option.keys[0]!, option.label, before, option.read(server.config));
    const custom = before === t("web.home.rowLock.diff.custom");
    if (!shown && custom) continue;
    for (const key of option.keys) seen.add(key);
  }

  if (!holdsCollections(row.sectionType)) {
    const same = sameLibraryChoice(libraryChoiceOf(row.config), libraryChoiceOf(server.config));
    const shown = add(
      "libraries",
      t("web.home.rowLock.diff.libraries"),
      librariesText(row.config, libraries),
      librariesText(server.config, libraries),
    );
    // One of them names a library this profile can't open.
    if (!same && !shown) unexplained = true;
  }
  for (const key of ["library_choice", ...OLDER_INCLUDE_KEYS]) seen.add(key);

  const sentence = (of: HomeRow) =>
    describeRow({ ...of, renamedFrom: undefined }, context)
      .map((part) =>
        typeof part === "string" ? part : "strong" in part ? part.strong : part.warning,
      )
      .join("");
  if (FILTER_SECTION_TYPES.has(row.sectionType)) {
    const { library_ids: _mine, sort, ...rules } = queryDefinitionFromSectionConfig(row.config);
    const {
      library_ids: _theirs,
      sort: serverSort,
      ...serverRules
    } = queryDefinitionFromSectionConfig(server.config);
    if (stableJson(rules) !== stableJson(serverRules)) {
      const shows = t("web.home.rowLock.diff.shows");
      if (!add("rules", shows, sentence(row), sentence(server))) {
        lines.push({
          key: "rules",
          label: t("web.home.rowLock.diff.rules"),
          after: t("web.home.rowLock.diff.rulesChange"),
        });
      }
    }
    if (
      stableJson(sort) !== stableJson(serverSort) &&
      !add(
        "sort",
        t("web.home.addRow.order"),
        ruleSortSummary(row.config),
        ruleSortSummary(server.config),
      )
    )
      unexplained = true;
    for (const key of QUERY_KEYS) seen.add(key);
  } else if (optionLines(row.sectionType).length === 0) {
    const other = (config: Config) => valuesOf(config, (key) => !seen.has(key));
    if (
      other(row.config) !== other(server.config) &&
      add("shows", t("web.home.rowLock.diff.shows"), sentence(row), sentence(server))
    )
      return lines;
  }

  const rest = (config: Config) => valuesOf(config, (key) => !seen.has(key));
  if (unexplained || rest(row.config) !== rest(server.config)) {
    lines.push({
      key: "other",
      label: t("web.home.rowLock.diff.otherOptions"),
      after: t("web.home.rowLock.diff.otherOptionsChange"),
    });
  }
  return lines;
}

/**
 * Everything unlocking a row changes about it, against the version the server
 * gives it then; null when the server doesn't say. The row's place is kept, so
 * it is not among them.
 */
export function serverDifferences(
  row: HomeRow,
  context: DescribeContext,
  libraries: RowLibraries["libraries"],
): ServerDifference[] | null {
  if (!row.serverVersion) return null;
  const server: HomeRow = { ...row, renamedFrom: undefined, ...row.serverVersion };
  const lines: ServerDifference[] = [];
  const add = (key: string, label: MessageKey, before: string, after: string) => {
    if (before !== after) lines.push({ key, label: t(label), before, after });
  };
  add("name", "web.home.rowLock.diff.name", homeRowTitle(row), homeRowTitle(server));
  if (!holdsCollections(row.sectionType))
    add(
      "titles",
      "web.home.rowLock.diff.titles",
      numberText(row.itemLimit),
      numberText(server.itemLimit),
    );
  lines.push(...configDifferences(row, server, context, libraries));
  const shown = t("web.home.rowLock.diff.shown");
  add(
    "shown",
    "web.home.rowLock.diff.visibility",
    row.shown ? shown : t("web.home.rowLock.diff.hidden"),
    shown,
  );
  const hero = (on: boolean) =>
    on ? t("web.home.rowLock.diff.yes") : t("web.home.rowLock.diff.no");
  add("hero", "web.home.rowLock.diff.hero", hero(row.hero), hero(server.hero));
  return lines;
}
