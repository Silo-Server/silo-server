/**
 * This oracle owns the Home layout file's round trip: what
 * `buildHomeLayoutFile` writes for a profile's stored rows, and what
 * `parseHomeLayoutFile` reads back from that file or from a hand-edited one.
 * It owns `src/lib/homeLayoutTransfer.ts#buildHomeLayoutFile` and
 * `#parseHomeLayoutFile`.
 *
 * ```ts
 * buildHomeLayoutFile({ pages: [{ scope: "home", overrides: [stored] }], ... })
 * // → each stored row in the write shape: only fields that change something, no ID or timestamps
 * parseHomeLayoutFile(JSON.stringify(exported)) // → { ok: true, file: exported }
 * parseHomeLayoutFile(editedText) // → its valid libraries, pages, fields and tokens, or the reason it is refused
 * parseHomeLayoutFile(anyText) // → { ok: true, file } or { ok: false, error }, never a throw
 * ```
 *
 * The server stores a row title of up to 200 characters, counting each
 * Unicode character once (huma counts runes). Is a title of 101 emoji, which
 * is 202 UTF-16 code units in JavaScript, still a title after export and
 * import?
 *
 * Two parts make that question necessary. The write shape: a stored row reads
 * back with every field present (`null`, `false` or `""` meaning "keep the
 * admin value"), and the file carries only the fields that change something.
 * The write contract: `SectionOverrideWrite` in
 * `internal/apiv2/profile_sections.go` caps `title` and `user_title` at 200
 * characters, `section_id` at 128, `section_type` and `user_section_type` at
 * 64, sets `position >= 0` (a Go `int`, so below 2^63) and
 * `1 <= item_limit <= 500`. Import keeps only values that contract accepts,
 * so a hand-edited file cannot make the save fail or smuggle other keys in.
 *
 * Laws. (1) Round trip: for every set of pages of stored rows the server can
 * return, the export holds each row in the write shape, and importing the
 * exported text gives back that same file ("Export refuses to write a larger
 * file and import refuses to read one, so every export can be imported",
 * `homeLayoutTransfer.ts`, `HOME_LAYOUT_MAX_LENGTH`). The edge is a title
 * whose characters lie outside the Basic Multilingual Plane: counted in code
 * units it passes 200 at 101 characters. A caller sees the import succeed
 * and the row lose its custom title. (2) Edited files: for every text, the
 * import refuses one that is too large, not JSON, not an export, from a
 * newer version, or damaged, in that order and with that message. Otherwise
 * it keeps the valid libraries; the first page of each scope that has an
 * override list, leaving out a page that only damaged rows emptied; in each
 * page, the override fields the write contract accepts ("Keeps the members
 * the write contract accepts", `sanitizeOverride`); and the page's tokens,
 * once each, or none when the list is malformed or past 10,000. A caller who
 * sees a value kept that the server refuses gets a failed page save. (3) No
 * throw: for every text, `parseHomeLayoutFile` returns a result.
 *
 * How the oracle knows. The round-trip model writes the expected file from
 * the plan using the schema's "keeps the admin value" rules, and the check
 * compares it with the object the export builds and with the import of the
 * downloaded JSON. Histories generate titles up to the server's limit,
 * counted in characters, astral ones included, and constructed histories put
 * a 200-emoji title and an ASCII title at the limit on every run. The
 * edited-file histories vary every level of a file (the text, the root, the
 * header fields, libraries, pages, rows and tokens), and constructed
 * histories put each refusal, the size limit and one past it, the token cap
 * and one past it, a duplicate page, zero IDs, and every field one past its
 * limit on every run. Counting a field's characters stops once they pass the
 * limit, so the edited-file law also bounds its work.
 *
 * Limits. Round-trip histories never repeat a token: the server issues one
 * per distinct row. The size limit is checked with ASCII padding only, where
 * bytes and UTF-16 code units agree. A damaged page is never followed by a
 * valid page of the same scope. Library IDs are checked for a positive
 * integer only. The import planning after parsing (library mapping, skips,
 * merges) belongs to another oracle.
 */
import fc from "fast-check";
import { differs, oracleProperty, pass, type Observation } from "@tanstack/oracles";
import type { components } from "@/api/v2/schema";
import { t } from "@/i18n";
import { buildHomeLayoutFile, parseHomeLayoutFile } from "@/lib/homeLayoutTransfer";

type StoredRow = components["schemas"]["SectionOverride"];

// ---- The write contract (internal/apiv2/profile_sections.go) ----------------

/** Characters as the server counts them: Unicode code points (Go runes). */
const characters = (value: string) => [...value].length;
const CONTRACT = {
  sectionId: 128,
  sectionType: 64,
  title: 200,
  itemLimitMax: 500,
  // `position` is a Go int (int64); a larger JSON number fails to decode.
  positionBound: 2 ** 63,
} as const;

// ---- Histories --------------------------------------------------------------

// Any text up to a field's limit. Short strings of any code point, plus long
// ones of ASCII, Latin and astral characters, so every length up to the limit
// is likely and shrinking stays cheap.
const text = (max: number) =>
  fc.oneof(
    fc.string({ unit: "binary", maxLength: Math.min(max, 12) }),
    fc.string({ unit: fc.constantFrom("🎬", "x", "é"), maxLength: max, size: "max" }),
  );
const jsonRecord = fc.dictionary(fc.string({ maxLength: 4 }), fc.jsonValue({ maxDepth: 1 }), {
  maxKeys: 2,
});

/** A stored row as `GET /api/v2/profile/sections` returns it. */
const storedRow = fc.record(
  {
    // Client-chosen; a UUID by convention, empty when the client saved none.
    id: fc.stringMatching(/^[0-9a-f-]{0,36}$/),
    created_at: fc.constant(null),
    updated_at: fc.constant(null),
    section_id: text(CONTRACT.sectionId),
    position: fc.option(fc.nat(10_000)),
    hidden: fc.boolean(),
    removed: fc.boolean(),
    section_type: text(CONTRACT.sectionType),
    title: text(CONTRACT.title),
    featured: fc.option(fc.boolean()),
    item_limit: fc.option(fc.integer({ min: 1, max: CONTRACT.itemLimitMax })),
    config: jsonRecord,
    is_user_added: fc.boolean(),
    user_section_type: text(CONTRACT.sectionType),
    user_title: text(CONTRACT.title),
    user_config: jsonRecord,
  },
  {
    requiredKeys: [
      "id",
      "created_at",
      "updated_at",
      "section_id",
      "position",
      "hidden",
      "removed",
      "section_type",
      "title",
      "featured",
      "item_limit",
      "is_user_added",
      "user_section_type",
      "user_title",
    ],
  },
);

/** One page's stored rows and its server-row tokens (unique, as the server issues them). */
const pageContent = fc.record({
  overrides: fc.array(storedRow, { maxLength: 2 }),
  tokens: fc.option(fc.uniqueArray(fc.stringMatching(/^[0-9a-f]{1,64}$/), { maxLength: 4 }), {
    nil: undefined,
  }),
});

/** The export hook's input: the home page, then one page per library. */
const exportHistory = fc.record({
  serverId: fc.string({ maxLength: 12 }),
  exportedAtMs: fc.integer({ min: 0, max: 4_102_444_800_000 }),
  hideWatchedItems: fc.option(fc.boolean(), { nil: undefined }),
  home: pageContent,
  libraries: fc.uniqueArray(
    fc.record({
      id: fc.integer({ min: 1, max: 1_000 }),
      name: fc.string({ maxLength: 12 }),
      type: fc.constantFrom("movies", "tv", "audiobooks"),
      content: pageContent,
    }),
    { selector: (library) => library.id, maxLength: 2 },
  ),
});
type ExportHistory = typeof exportHistory extends fc.Arbitrary<infer T> ? T : never;

// ---- Law 1: round trip ------------------------------------------------------

const ROUND_TRIP = "export imports unchanged";

/**
 * The write shape of a stored row. Each rule is the schema's own: `null`,
 * `false` and `""` keep the admin value (SectionOverride in the v2 schema),
 * so they are left out; ID and timestamps are not part of a write.
 */
function writeShape(row: StoredRow): Record<string, unknown> {
  const write: Record<string, unknown> = {};
  if (row.section_id !== "") write.section_id = row.section_id;
  if (row.position !== null) write.position = row.position;
  if (row.hidden) write.hidden = true;
  if (row.removed) write.removed = true;
  if (row.section_type !== "") write.section_type = row.section_type;
  if (row.title !== "") write.title = row.title;
  if (row.featured !== null) write.featured = row.featured;
  if (row.item_limit !== null) write.item_limit = row.item_limit;
  if (row.config !== undefined) write.config = row.config;
  if (row.is_user_added) write.is_user_added = true;
  if (row.user_section_type !== "") write.user_section_type = row.user_section_type;
  if (row.user_config !== undefined) write.user_config = row.user_config;
  if (row.user_title !== "") write.user_title = row.user_title;
  return write;
}

function expectedPage(
  scope: "home" | "library",
  libraryId: number | undefined,
  content: ExportHistory["home"],
) {
  return {
    scope,
    ...(scope === "library" ? { library_id: libraryId } : {}),
    overrides: content.overrides.map(writeShape),
    ...(content.tokens ? { server_section_tokens: content.tokens } : {}),
  };
}

/** The file the export owes: the input, in the documented file format. */
function expectedExport(history: ExportHistory) {
  return {
    format: "silo-home-layout",
    version: 1,
    exported_at: new Date(history.exportedAtMs).toISOString(),
    server_id: history.serverId,
    libraries: history.libraries.map(({ id, name, type }) => ({ id, name, type })),
    ...(history.hideWatchedItems !== undefined
      ? { hide_watched_items: history.hideWatchedItems }
      : {}),
    pages: [
      expectedPage("home", undefined, history.home),
      ...history.libraries.map((library) => expectedPage("library", library.id, library.content)),
    ],
  };
}

const allRows = (history: ExportHistory) => [
  ...history.home.overrides,
  ...history.libraries.flatMap((library) => library.content.overrides),
];
const astralLong = (value: string) => characters(value) > 100 && value.length > CONTRACT.title;

oracleProperty({
  id: "home-layout-round-trip",
  owns: [
    "src/lib/homeLayoutTransfer.ts#buildHomeLayoutFile",
    "src/lib/homeLayoutTransfer.ts#parseHomeLayoutFile",
  ],
  law: {
    statement:
      "For every set of pages of stored rows the server can return, the export holds each row in the write shape, and importing the exported text gives back the same file.",
    authority:
      "homeLayoutTransfer.ts HOME_LAYOUT_MAX_LENGTH: 'so every export can be imported'; overrideToWrite: 'The write shape of a stored override, without its ID and timestamps'; SectionOverride schema: null, false and empty keep the admin value; field limits in internal/apiv2/profile_sections.go SectionOverrideWrite.",
    limits:
      "Duplicate server_section_tokens are not generated (the server issues one per distinct row). The byte-size limit is not exercised.",
  },
  histories: {
    arbitrary: exportHistory,
    runs: 60,
    fixedSeeds: [1],
    states: ["empty page", "astral title past 100 characters", "title at the limit"],
    constructed: [
      {
        name: "200 emoji title",
        enters: ["astral title past 100 characters", "title at the limit"],
        build: (base): ExportHistory => ({
          ...base,
          home: {
            ...base.home,
            overrides: [
              {
                id: "",
                created_at: null,
                updated_at: null,
                section_id: "s-continue",
                position: null,
                hidden: false,
                removed: false,
                section_type: "",
                title: "🎬".repeat(CONTRACT.title),
                featured: null,
                item_limit: null,
                is_user_added: false,
                user_section_type: "",
                user_title: "",
              },
              ...base.home.overrides.slice(0, 1),
            ],
          },
        }),
      },
      {
        name: "ascii titles at the limit",
        enters: ["title at the limit"],
        build: (base): ExportHistory => ({
          ...base,
          libraries: [],
          home: {
            tokens: base.home.tokens,
            overrides: [
              {
                id: "0b",
                created_at: null,
                updated_at: null,
                section_id: "",
                position: 0,
                hidden: false,
                removed: false,
                section_type: "",
                title: "",
                featured: false,
                item_limit: 1,
                is_user_added: true,
                user_section_type: "hidden_gems",
                user_title: "x".repeat(CONTRACT.title),
                config: {},
              },
            ],
          },
          hideWatchedItems: false,
        }),
      },
      {
        name: "no rows",
        enters: ["empty page"],
        build: (base): ExportHistory => ({ ...base, home: { ...base.home, overrides: [] } }),
      },
    ],
  },
  // An empty page is any page without rows; a long astral title is one the
  // code-unit count and the character count disagree on.
  reached: (plan) => {
    const states: string[] = [];
    const pages = [plan.home, ...plan.libraries.map((library) => library.content)];
    if (pages.some((page) => page.overrides.length === 0)) states.push("empty page");
    const titles = allRows(plan).flatMap((row) => [row.title, row.user_title]);
    if (titles.some(astralLong)) states.push("astral title past 100 characters");
    if (titles.some((title) => characters(title) === CONTRACT.title)) {
      states.push("title at the limit");
    }
    return states;
  },
  model: (plan) => expectedExport(plan),
  driver: (plan, observe) => {
    let file: ReturnType<typeof buildHomeLayoutFile>;
    try {
      file = buildHomeLayoutFile({
        serverId: plan.serverId,
        exportedAt: new Date(plan.exportedAtMs),
        libraries: plan.libraries.map(({ id, name, type }) => ({ id, name, type })),
        hideWatchedItems: plan.hideWatchedItems,
        pages: [
          { scope: "home", overrides: plan.home.overrides, serverSectionTokens: plan.home.tokens },
          ...plan.libraries.map((library) => ({
            scope: "library" as const,
            libraryId: library.id,
            overrides: library.content.overrides,
            serverSectionTokens: library.content.tokens,
          })),
        ],
      });
    } catch (error) {
      observe("exported", { threw: String(error) });
      return;
    }
    // The object the export hook serializes, before JSON drops undefined fields.
    observe("exported", file);
    // The text the export hook downloads.
    const downloaded = `${JSON.stringify(file, null, 2)}\n`;
    try {
      observe("imported", parseHomeLayoutFile(downloaded));
    } catch (error) {
      observe("imported", { threw: String(error) });
    }
  },
  check: (_plan, observations, expected) => {
    const value = (checkpoint: string) =>
      observations.find((o) => o.checkpoint === checkpoint)?.value;
    // The import reads the downloaded JSON, which stores -0 as 0, so it owes
    // the model's file after a JSON round trip.
    return (
      differs("exported", ROUND_TRIP, value("exported"), expected) ??
      differs("imported", ROUND_TRIP, value("imported"), {
        ok: true,
        file: JSON.parse(JSON.stringify(expected)) as unknown,
      }) ??
      pass
    );
  },
  calibrations: [
    {
      name: "import drops a title",
      law: ROUND_TRIP,
      history: { constructed: "ascii titles at the limit" },
      corrupt: (trace) =>
        trace.map((o): Observation => {
          if (o.checkpoint !== "imported") return o;
          const result = structuredClone(o.value) as {
            file: { pages: Array<{ overrides: Array<Record<string, unknown>> }> };
          };
          const row = result.file.pages[0]?.overrides[0];
          if (row) delete row.user_title;
          return { checkpoint: o.checkpoint, value: result };
        }),
    },
    {
      name: "export keeps the row ID",
      law: ROUND_TRIP,
      history: { constructed: "ascii titles at the limit" },
      corrupt: (trace) =>
        trace.map((o): Observation => {
          if (o.checkpoint !== "exported") return o;
          const file = structuredClone(o.value) as {
            pages: Array<{ overrides: Array<Record<string, unknown>> }>;
          };
          const row = file.pages[0]?.overrides[0];
          if (row) row.id = "0b";
          return { checkpoint: o.checkpoint, value: file };
        }),
    },
  ],
});

// ---- Law 2: an edited file imports only what the format accepts ----------

const EDITED = "import keeps only accepted parts";

/** A value a hand edit could leave in an override field: any JSON, weighted toward each field's edges. */
const editedValue = fc.oneof(
  fc.string({ unit: "binary", maxLength: 12 }),
  fc.string({ unit: fc.constantFrom("🎬", "x", "é"), maxLength: 260, size: "max" }),
  fc.integer({ min: -2, max: 600 }),
  fc.constantFrom(0, -0, 0.5, 1.5, 500, 501, 2 ** 53, 2 ** 63, 1e300),
  fc.boolean(),
  fc.constant(null),
  jsonRecord,
  fc.array(fc.integer(), { maxLength: 2 }),
);
const editedRow = fc.record(
  {
    section_id: editedValue,
    position: editedValue,
    hidden: editedValue,
    removed: editedValue,
    section_type: editedValue,
    title: editedValue,
    featured: editedValue,
    item_limit: editedValue,
    config: editedValue,
    is_user_added: editedValue,
    user_section_type: editedValue,
    user_config: editedValue,
    user_title: editedValue,
  },
  { requiredKeys: [] },
);
type EditedRow = typeof editedRow extends fc.Arbitrary<infer T> ? T : never;

/** An ID or number field after an edit: valid ones, their edges, and other types. */
const editedId = fc.oneof(fc.integer({ min: 1, max: 3 }), fc.constantFrom(0, -1, 1.5, "2", null));
/** A server-row token after an edit: valid hex, empty, too long, not text. */
const editedToken = fc.oneof(
  fc.constantFrom("a1", "b2", "c3"),
  fc.constantFrom("", "f".repeat(128), "f".repeat(129), 7),
);
const editedPage = fc.record(
  {
    scope: fc.constantFrom("home", "library", "other", 1),
    library_id: editedId,
    // An override list may hold rows, or values that are not rows.
    overrides: fc.oneof(
      fc.array(fc.oneof(editedRow, fc.constantFrom(null, 3, "row")), { maxLength: 2 }),
      fc.constantFrom(null, "rows"),
    ),
    server_section_tokens: fc.oneof(
      fc.array(editedToken, { maxLength: 3 }),
      fc.constantFrom(null, "a1"),
    ),
  },
  { requiredKeys: ["overrides"] },
);
const editedLibrary = fc.oneof(
  fc.record(
    {
      id: editedId,
      name: fc.oneof(fc.string({ maxLength: 4 }), fc.constant(1)),
      type: fc.constantFrom("movies", 2),
    },
    { requiredKeys: [] },
  ),
  fc.constantFrom(null, "library"),
);

/**
 * A hand-edited file. `text` says how it reaches the import: as JSON, as text
 * that is not JSON, or as JSON padded with spaces to exactly the size limit or
 * one past it. `tokenCount` replaces the first page's tokens with that many
 * distinct valid ones, to reach the per-page token cap.
 */
const editedFileHistory = fc.record({
  text: fc.constantFrom(
    "json",
    "json",
    "json",
    "json",
    "not json",
    "at the size limit",
    "past the size limit",
  ),
  root: fc.constantFrom("object", "object", "object", "array", "null"),
  file: fc.record(
    {
      format: fc.constantFrom("silo-home-layout", "silo-home-layout", "other"),
      version: fc.constantFrom(1, 1, 1, 2, 0, "1"),
      server_id: fc.oneof(fc.string({ maxLength: 4 }), fc.constant(3)),
      exported_at: fc.oneof(fc.string({ maxLength: 4 }), fc.constant(3)),
      hide_watched_items: fc.oneof(fc.boolean(), fc.constant("yes")),
      libraries: fc.oneof(fc.array(editedLibrary, { maxLength: 3 }), fc.constant("libraries")),
      pages: fc.oneof(fc.array(editedPage, { maxLength: 4 }), fc.constant("pages")),
    },
    { requiredKeys: ["format", "version", "server_id", "pages"] },
  ),
  tokenCount: fc.constantFrom(0, 0, 0, 10_000, 10_001),
});
type EditedFileHistory = typeof editedFileHistory extends fc.Arbitrary<infer T> ? T : never;

const SIZE_LIMIT = 5 * 1024 * 1024;
const MAX_PAGE_TOKENS = 10_000;

/** The JSON value the history describes, before it becomes text. */
function editedValueOf(history: EditedFileHistory): unknown {
  if (history.root === "array") return [history.file];
  if (history.root === "null") return null;
  if (history.tokenCount === 0 || !Array.isArray(history.file.pages)) return history.file;
  const [first, ...rest] = history.file.pages as Array<Record<string, unknown>>;
  if (!first) return history.file;
  const tokens = Array.from({ length: history.tokenCount }, (_, i) => `t${i}`);
  return { ...history.file, pages: [{ ...first, server_section_tokens: tokens }, ...rest] };
}

/** The text the import reads. Test mechanics: the model and the driver both start from it. */
function editedText(history: EditedFileHistory): string {
  const json = JSON.stringify(editedValueOf(history));
  if (history.text === "not json") return json.slice(0, -1) || "{";
  if (history.text === "json") return json;
  const length = history.text === "at the size limit" ? SIZE_LIMIT : SIZE_LIMIT + 1;
  return json + " ".repeat(Math.max(0, length - json.length));
}

const isRecord = (value: unknown): value is Record<string, unknown> =>
  typeof value === "object" && value !== null && !Array.isArray(value);
const textWithin = (value: unknown, max: number): value is string =>
  typeof value === "string" && characters(value) <= max;
const filledText = (value: unknown, max: number): value is string =>
  textWithin(value, max) && value !== "";
const integerIn = (value: unknown, min: number, maxExclusive: number): value is number =>
  typeof value === "number" && Number.isInteger(value) && value >= min && value < maxExclusive;
const positiveId = (value: unknown): value is number => integerIn(value, 1, Infinity);

/** The write a server would accept from this row: each field, only when the contract accepts it. */
function acceptedWrite(row: Record<string, unknown>): Record<string, unknown> {
  const write: Record<string, unknown> = {};
  if (filledText(row.section_id, CONTRACT.sectionId)) write.section_id = row.section_id;
  if (integerIn(row.position, 0, CONTRACT.positionBound)) write.position = row.position;
  if (row.hidden === true) write.hidden = true;
  if (row.removed === true) write.removed = true;
  if (filledText(row.section_type, CONTRACT.sectionType)) write.section_type = row.section_type;
  if (filledText(row.title, CONTRACT.title)) write.title = row.title;
  if (typeof row.featured === "boolean") write.featured = row.featured;
  if (integerIn(row.item_limit, 1, CONTRACT.itemLimitMax + 1)) write.item_limit = row.item_limit;
  if (isRecord(row.config)) write.config = row.config;
  if (row.is_user_added === true) write.is_user_added = true;
  if (filledText(row.user_section_type, CONTRACT.sectionType)) {
    write.user_section_type = row.user_section_type;
  }
  if (isRecord(row.user_config)) write.user_config = row.user_config;
  if (filledText(row.user_title, CONTRACT.title)) write.user_title = row.user_title;
  return write;
}

/**
 * A page's tokens: absent stays absent (an export from before tokens); a list
 * that is not a list, is over the cap, or holds a token that is not 1 to 128
 * characters becomes empty, so the import offers no rows to hide; a repeated
 * token counts once (a token names one server row).
 */
function acceptedTokens(raw: unknown): string[] | undefined {
  if (raw === undefined) return undefined;
  if (!Array.isArray(raw) || raw.length > MAX_PAGE_TOKENS) return [];
  if (!raw.every((token) => filledText(token, 128))) return [];
  return [...new Set(raw as string[])];
}

/**
 * The result the import owes for a text. The refusals and their order are the
 * function's own comments and messages; what an accepted file keeps is the
 * format (HomeLayoutFile) and the write contract.
 */
function expectedImport(history: EditedFileHistory): unknown {
  const text = editedText(history);
  const refuse = (key: Parameters<typeof t>[0]) => ({ ok: false, error: t(key) });
  if (text.length > SIZE_LIMIT) return refuse("web.home.layout.tooLarge");
  if (history.text === "not json") return refuse("web.home.layout.transfer.invalidJson");
  // The file as stored: JSON writes -0 as 0.
  const data = JSON.parse(text) as unknown;
  if (!isRecord(data) || data.format !== "silo-home-layout") {
    return refuse("web.home.layout.transfer.notExport");
  }
  if (typeof data.version === "number" && data.version > 1) {
    return refuse("web.home.layout.transfer.newerVersion");
  }
  if (data.version !== 1 || typeof data.server_id !== "string" || !Array.isArray(data.pages)) {
    return refuse("web.home.layout.transfer.damaged");
  }
  const libraries = (Array.isArray(data.libraries) ? data.libraries : []).flatMap((raw: unknown) =>
    isRecord(raw) &&
    positiveId(raw.id) &&
    typeof raw.name === "string" &&
    typeof raw.type === "string"
      ? [{ id: raw.id, name: raw.name, type: raw.type }]
      : [],
  );
  const pages: unknown[] = [];
  const seen = new Set<string>();
  for (const raw of data.pages as unknown[]) {
    if (!isRecord(raw) || !Array.isArray(raw.overrides)) continue;
    const key =
      raw.scope === "home"
        ? "home"
        : raw.scope === "library" && positiveId(raw.library_id)
          ? `library ${raw.library_id}`
          : null;
    if (key === null || seen.has(key)) continue;
    seen.add(key);
    const overrides = (raw.overrides as unknown[]).filter(isRecord).map(acceptedWrite);
    // An empty page restores the server's rows, so a page emptied by
    // dropping damaged entries is left out.
    if (raw.overrides.length > 0 && overrides.length === 0) continue;
    const tokens = acceptedTokens(raw.server_section_tokens);
    pages.push({
      scope: raw.scope,
      ...(raw.scope === "library" ? { library_id: raw.library_id } : {}),
      overrides,
      ...(tokens !== undefined ? { server_section_tokens: tokens } : {}),
    });
  }
  return {
    ok: true,
    file: {
      format: "silo-home-layout",
      version: 1,
      exported_at: typeof data.exported_at === "string" ? data.exported_at : "",
      server_id: data.server_id,
      libraries,
      ...(typeof data.hide_watched_items === "boolean"
        ? { hide_watched_items: data.hide_watched_items }
        : {}),
      pages,
    },
  };
}

/** A valid file with these pages; the constructed histories start here. */
const withPages = (
  base: EditedFileHistory,
  pages: Array<Record<string, unknown>>,
  libraries: Array<Record<string, unknown>> = [],
): EditedFileHistory => ({
  ...base,
  text: "json",
  root: "object",
  tokenCount: 0,
  file: {
    format: "silo-home-layout",
    version: 1,
    server_id: "s",
    libraries,
    pages: pages as EditedFileHistory["file"]["pages"],
  } as EditedFileHistory["file"],
});

/** A valid file with one page that holds `row`; the constructed histories start here. */
const withRow = (base: EditedFileHistory, row: EditedRow): EditedFileHistory => ({
  ...base,
  text: "json",
  root: "object",
  tokenCount: 0,
  file: {
    ...base.file,
    format: "silo-home-layout",
    version: 1,
    server_id: "s",
    pages: [{ scope: "home", overrides: [row] }],
  },
});

oracleProperty({
  id: "home-layout-edited-file",
  owns: ["src/lib/homeLayoutTransfer.ts#parseHomeLayoutFile"],
  // A hand-edited field can be megabytes long: counting its characters stops
  // once they pass the limit, and a full count is a regression.
  work: { ratio: 1.07 },
  law: {
    statement:
      "For every text, the import refuses one that is too large, not JSON, not an export, from a newer version, or damaged, with that reason; otherwise it keeps the file's valid libraries, the first page of each scope that has an override list, and in each page the override fields the write contract accepts (characters counted as the server counts them) and the page's valid tokens, and drops everything else.",
    authority:
      "homeLayoutTransfer.ts parseHomeLayoutFile and its comments (the refusal messages in order; 'a page emptied by dropping damaged entries is left out'); sanitizeOverride: 'Keeps the members the write contract accepts'; sanitizeServerSectionTokens: 'a malformed or oversized list becomes []'; limits from internal/apiv2/profile_sections.go SectionOverrideWrite (huma counts maxLength in runes).",
    limits:
      "The size limit is checked with ASCII padding only, where bytes and UTF-16 code units agree. A damaged page is never followed by a valid page of the same scope. Library IDs and a page's library_id are checked for a positive integer only. A config record is kept as it is: the server validates it against the recipe.",
  },
  histories: {
    arbitrary: editedFileHistory,
    runs: 120,
    fixedSeeds: [1],
    states: [
      "astral title past 100 characters",
      "item limit at the contract edge",
      "duplicate page",
      "token cap",
      "size limit",
      "page emptied by damage",
      "past a limit",
      "zero ID",
      "damaged tokens",
    ],
    constructed: [
      {
        name: "101 emoji title",
        enters: ["astral title past 100 characters"],
        build: (base): EditedFileHistory => withRow(base, { title: "🎬".repeat(101) }),
      },
      {
        name: "item limit 500 and 501",
        enters: ["item limit at the contract edge"],
        build: (base): EditedFileHistory => ({
          ...withRow(base, { item_limit: 500 }),
          file: {
            ...withRow(base, {}).file,
            pages: [
              { scope: "home", overrides: [{ item_limit: 500 }] },
              { scope: "library", library_id: 1, overrides: [{ item_limit: 501, hidden: true }] },
            ],
          },
        }),
      },
      {
        name: "ascii title at the limit",
        enters: [],
        build: (base): EditedFileHistory => withRow(base, { title: "x".repeat(CONTRACT.title) }),
      },
      {
        name: "past the character limits",
        enters: ["past a limit"],
        build: (base): EditedFileHistory =>
          withPages(base, [
            {
              scope: "home",
              overrides: [
                {
                  section_id: "x".repeat(CONTRACT.sectionId + 1),
                  section_type: "x".repeat(CONTRACT.sectionType + 1),
                  title: "x".repeat(CONTRACT.title + 1),
                  user_title: "🎬".repeat(260),
                  user_section_type: "é".repeat(CONTRACT.sectionType + 1),
                  position: 0.5,
                  item_limit: 1.5,
                },
              ],
            },
            { scope: "library", library_id: 1, overrides: [{ position: 2 ** 63, hidden: true }] },
          ]),
      },
      {
        name: "zero IDs",
        enters: ["zero ID"],
        build: (base): EditedFileHistory =>
          withPages(
            base,
            [
              { scope: "library", library_id: 0, overrides: [{ hidden: true }] },
              { scope: "library", library_id: 1, overrides: [{ removed: true }] },
            ],
            [
              { id: 0, name: "a", type: "movies" },
              { id: 1, name: "b", type: "movies" },
            ],
          ),
      },
      {
        name: "damaged and repeated tokens",
        enters: ["damaged tokens"],
        build: (base): EditedFileHistory =>
          withPages(base, [
            { scope: "home", overrides: [], server_section_tokens: [7] },
            { scope: "library", library_id: 1, overrides: [], server_section_tokens: [""] },
            {
              scope: "library",
              library_id: 2,
              overrides: [],
              server_section_tokens: ["f".repeat(129)],
            },
            {
              scope: "library",
              library_id: 3,
              overrides: [],
              server_section_tokens: ["a1", "b2", "a1"],
            },
          ]),
      },
      {
        name: "two home pages",
        enters: ["duplicate page"],
        build: (base): EditedFileHistory => ({
          ...withRow(base, { hidden: true }),
          file: {
            ...withRow(base, {}).file,
            pages: [
              { scope: "home", overrides: [{ hidden: true }] },
              { scope: "home", overrides: [{ removed: true }] },
            ],
          },
        }),
      },
      {
        name: "10000 and 10001 tokens",
        enters: ["token cap"],
        build: (base): EditedFileHistory => ({ ...withRow(base, {}), tokenCount: 10_000 }),
      },
      {
        name: "one past the token cap",
        enters: ["token cap"],
        build: (base): EditedFileHistory => ({ ...withRow(base, {}), tokenCount: 10_001 }),
      },
      {
        name: "exactly the size limit",
        enters: ["size limit"],
        build: (base): EditedFileHistory => ({ ...withRow(base, {}), text: "at the size limit" }),
      },
      {
        name: "one past the size limit",
        enters: ["size limit"],
        build: (base): EditedFileHistory => ({ ...withRow(base, {}), text: "past the size limit" }),
      },
      {
        name: "only damaged rows",
        enters: ["page emptied by damage"],
        build: (base): EditedFileHistory => ({
          ...withRow(base, {}),
          file: { ...withRow(base, {}).file, pages: [{ scope: "home", overrides: [null] }] },
        }),
      },
    ],
  },
  reached: (plan) => {
    const states: string[] = [];
    const pages = Array.isArray(plan.file.pages) ? plan.file.pages : [];
    const rows = pages.flatMap((page) => (Array.isArray(page.overrides) ? page.overrides : []));
    const records = rows.filter(isRecord);
    if (records.some((row) => typeof row.title === "string" && astralLong(row.title))) {
      states.push("astral title past 100 characters");
    }
    if (records.some((row) => row.item_limit === 500 || row.item_limit === 501)) {
      states.push("item limit at the contract edge");
    }
    const scopes = pages.map((page) => `${String(page.scope)} ${String(page.library_id)}`);
    if (new Set(scopes).size < scopes.length) states.push("duplicate page");
    if (plan.tokenCount > 0) states.push("token cap");
    if (plan.text === "at the size limit" || plan.text === "past the size limit") {
      states.push("size limit");
    }
    if (
      pages.some(
        (page) =>
          Array.isArray(page.overrides) &&
          page.overrides.length > 0 &&
          !page.overrides.some(isRecord),
      )
    ) {
      states.push("page emptied by damage");
    }
    if (
      records.some(
        (row) =>
          (typeof row.title === "string" && characters(row.title) > CONTRACT.title) ||
          row.position === 2 ** 63,
      )
    ) {
      states.push("past a limit");
    }
    if (pages.some((page) => page.library_id === 0)) states.push("zero ID");
    if (
      pages.some(
        (page) =>
          Array.isArray(page.server_section_tokens) &&
          (page.server_section_tokens.some((token) => !filledText(token, 128)) ||
            new Set(page.server_section_tokens).size < page.server_section_tokens.length),
      )
    ) {
      states.push("damaged tokens");
    }
    return states;
  },
  model: (plan) => expectedImport(plan),
  driver: (plan, observe) => {
    try {
      observe("imported", parseHomeLayoutFile(editedText(plan)));
    } catch (error) {
      observe("imported", { threw: String(error) });
    }
  },
  check: (_plan, observations, expected) =>
    differs("imported", EDITED, observations[0]?.value, expected) ?? pass,
  calibrations: [
    {
      name: "a title kept past the limit",
      law: EDITED,
      history: { constructed: "ascii title at the limit" },
      corrupt: (trace) =>
        trace.map((o) => {
          const result = structuredClone(o.value) as {
            file: { pages: Array<{ overrides: Array<Record<string, unknown>> }> };
          };
          const row = result.file.pages[0]?.overrides[0];
          if (row) row.title = "x".repeat(CONTRACT.title + 1);
          return { checkpoint: o.checkpoint, value: result };
        }),
    },
    {
      name: "the second home page wins",
      law: EDITED,
      history: { constructed: "two home pages" },
      corrupt: (trace) =>
        trace.map((o) => {
          const result = structuredClone(o.value) as {
            file: { pages: Array<{ overrides: Array<Record<string, unknown>> }> };
          };
          const page = result.file.pages[0];
          if (page) page.overrides = [{ removed: true }];
          return { checkpoint: o.checkpoint, value: result };
        }),
    },
  ],
});

// ---- Law 3: no throw --------------------------------------------------------

const NO_THROW = "import never throws";

const anyText = fc.oneof(
  fc.string({ unit: "binary", maxLength: 40 }),
  fc.jsonValue({ maxDepth: 3 }).map(
    (value) => JSON.stringify(value),
    (text) => {
      if (typeof text !== "string") throw new Error("not text");
      return JSON.parse(text) as fc.JsonValue;
    },
  ),
);

oracleProperty({
  id: "home-layout-parse-no-throw",
  owns: ["src/lib/homeLayoutTransfer.ts#parseHomeLayoutFile"],
  law: {
    statement:
      "For every text, parseHomeLayoutFile returns { ok: true, file } or { ok: false, error } with a non-empty error, and never throws.",
    authority:
      "HomeLayoutParseResult in homeLayoutTransfer.ts: the import preview renders the result's error, so a throw would break the dialog.",
    limits: "The error's wording is not checked here; the edited-file law checks it.",
  },
  histories: {
    arbitrary: anyText,
    runs: 150,
    fixedSeeds: [1],
    fixed: [{ name: "empty text", history: "" }],
  },
  model: () => "ok or error",
  driver: (plan, observe) => {
    try {
      const result = parseHomeLayoutFile(plan);
      observe(
        "result",
        result.ok
          ? "ok"
          : typeof result.error === "string" && result.error !== ""
            ? "error"
            : result,
      );
    } catch (error) {
      observe("result", { threw: String(error) });
    }
  },
  check: (_plan, observations) => {
    const value = observations[0]?.value;
    return value === "ok" || value === "error"
      ? pass
      : (differs("result", NO_THROW, value, "ok or error") ?? pass);
  },
  calibrations: [
    {
      name: "a throw",
      law: NO_THROW,
      history: { fixed: "empty text" },
      corrupt: (trace) => trace.map((o) => ({ checkpoint: o.checkpoint, value: { threw: "x" } })),
    },
  ],
});
