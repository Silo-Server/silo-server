/**
 * This oracle owns which subtitle track the web player starts with: the
 * ranking `findPreferredSubtitleIndex` applies to the tracks of one language,
 * the Off, Auto and Always rules of `resolveSubtitleAutoSelect` when no
 * remembered track is set, and the source order of `sortSubtitlesBySource`.
 * It owns those three functions in `src/player/utils/subtitleSort.ts`.
 *
 * ```ts
 * findPreferredSubtitleIndex([enUS, en, enGB], "en-US") // → enUS.index: exact tag, then bare language, then another variant
 * findPreferredSubtitleIndex([forcedEn, sdhEn, pgsEn], "en") // → pgsEn.index: full dialogue first, then plain, then text, then embedded
 * resolveSubtitleAutoSelect({ mode: "auto", audioLanguage: "fre", preferredLanguage: "en", ... }) // → the best English track
 * resolveSubtitleAutoSelect({ mode: "auto", audioLanguage: "eng", preferredLanguage: "en", ... }) // → the English forced track, when forced subtitles are on
 * sortSubtitlesBySource(tracks) // → embedded, then external, then downloaded
 * ```
 *
 * A file has an embedded PGS track and an external SRT track, both full
 * English. Embedded usually wins, so which plays? The SRT: embedded PGS is
 * drawn by the player and needs no burn-in, so both pass the first tier, and
 * text beats an image before the source is looked at. Make the PGS track
 * external too and it loses earlier, on the burn-in tier, because an external
 * PGS file is burned in.
 *
 * Three parts decide a pick. The language rank: a track tagged with exactly
 * the wanted tag (after ISO 639-2 and BCP 47 aliases, so `eng` is `en`) beats
 * a bare track of the same language, which beats another regional variant. The
 * tiers, inside one language rank, each breaking ties in the one before: a
 * track the player draws beats one that needs a burn-in; full dialogue beats
 * forced and plain beats SDH; text beats an image; embedded beats external
 * beats downloaded. The mode: Off shows only the forced track in the audio's
 * language, when forced subtitles are on; Always shows the subtitle language's
 * best track; Auto does that unless the audio is already in the subtitle
 * language, when it acts like Off, and treats unknown audio as a different
 * language.
 *
 * Laws. (1) Ranking: for every track list and wanted language,
 * `findPreferredSubtitleIndex` returns the index of a track at the best
 * language rank and, among those, at the best tiers, or -1 when no track is in
 * the language (doc comments on `trackPriority` and
 * `findPreferredSubtitleIndex`; burn-in from `subtitleNeedsBurnIn`). (2) Modes:
 * for every track list, mode, subtitle and audio language and forced setting,
 * with no remembered track, `resolveSubtitleAutoSelect` returns the track the
 * rules above pick, or null (its doc comment; the `playback.show_forced_subtitles`
 * description "Show subtitles for foreign-language dialogue even when subtitles
 * are off"). (3) Source order: `sortSubtitlesBySource` returns the same tracks
 * with every embedded track before every external one and every external one
 * before every downloaded one.
 *
 * How the oracle knows. The model holds its own table of how each generated
 * spelling canonicalizes (from the ISO 639-2 and BCP 47 aliases, not from
 * `languageTags.ts`), ranks by the rules above, and predicts the set of tracks
 * a pick may return: tracks tied on every rank and tier are all allowed, since
 * nothing orders them. Constructed histories put exact-over-bare,
 * bare-over-variant, a burn-in that is the only match, a source tie-break, and
 * every mode branch on each run.
 *
 * Limits. A remembered track (`preferredTrackSignature`) is not generated:
 * how its exact match and its similarity score rank against the language
 * rules is undecided on the web. Norwegian `nb` and `no` count as different
 * languages, as `Intl.Locale` has them; the generated languages leave them
 * out. Auto compares audio and subtitle languages by base language, so
 * `pt-BR` audio counts as already in `pt-PT`.
 */
import fc from "fast-check";
import { differs, oracleProperty, pass, violation, type Observation } from "@tanstack/oracles";
import type { PlayerSubtitleInfo, SubtitleMode } from "../types";
import {
  findPreferredSubtitleIndex,
  resolveSubtitleAutoSelect,
  sortSubtitlesBySource,
} from "./subtitleSort";

// ---- The model's language table ---------------------------------------------

/**
 * How each generated spelling reads as a language, from the standards: ISO
 * 639-2 bibliographic and terminology codes fold to their 639-1 code, region
 * and script subtags stay, `und` and the original-language sentinel name no
 * language. Written here, not read from production.
 */
const LANGUAGE: Readonly<Record<string, string | null>> = {
  en: "en",
  eng: "en",
  EN: "en",
  "en-US": "en-US",
  en_GB: "en-GB",
  fr: "fr",
  fre: "fr",
  fra: "fr",
  "fr-CA": "fr-CA",
  pt: "pt",
  por: "pt",
  "pt-BR": "pt-BR",
  "pt-br": "pt-BR",
  "pt-PT": "pt-PT",
  zh: "zh",
  chi: "zh",
  "zh-Hant": "zh-Hant",
  iw: "he",
  he: "he",
  und: null,
  "": null,
  original: null,
  "x-silo-original": null,
};
const SPELLINGS = Object.keys(LANGUAGE);
const baseLanguage = (tag: string) => tag.split("-")[0];

/** 0 exact tag, 1 bare language, 2 another variant, -1 not this language. */
function languageRank(candidate: string, wanted: string): number {
  const have = LANGUAGE[candidate];
  const want = LANGUAGE[wanted];
  if (!have || !want) return -1;
  if (have === want) return 0;
  if (baseLanguage(have) !== baseLanguage(want)) return -1;
  return have.includes("-") ? 2 : 1;
}

// ---- The tiers ----------------------------------------------------------------

const CODECS = ["subrip", "ass", "hdmv_pgs_subtitle", "dvd_subtitle"] as const;
const IMAGE_CODECS: ReadonlySet<string> = new Set(["hdmv_pgs_subtitle", "dvd_subtitle"]);
const SOURCES = ["embedded", "external", "downloaded"] as const;

interface Track {
  language: string;
  codec: (typeof CODECS)[number];
  source: (typeof SOURCES)[number] | null;
  forced: boolean;
  hearingImpaired: boolean;
  burnInOnly: boolean;
}

/**
 * The player draws text tracks and embedded PGS itself; any other image track,
 * and any track the server marks burn-in only, is burned into the video
 * (subtitleCodecs.ts, subtitleNeedsBurnIn). An unknown source ranks as embedded.
 */
function needsBurnIn(track: Track): boolean {
  if (track.burnInOnly) return true;
  if (!IMAGE_CODECS.has(track.codec)) return false;
  return !(track.codec === "hdmv_pgs_subtitle" && (track.source ?? "embedded") === "embedded");
}
const sourceOrder = (track: Track) => SOURCES.indexOf(track.source ?? "embedded");
const tiers = (track: Track) => [
  needsBurnIn(track) ? 1 : 0,
  track.forced ? 1 : 0,
  track.hearingImpaired ? 1 : 0,
  IMAGE_CODECS.has(track.codec) ? 1 : 0,
  sourceOrder(track),
];
function compareTiers(a: number[], b: number[]): number {
  for (const [i, value] of a.entries()) {
    const other = b[i] ?? 0;
    if (value !== other) return value - other;
  }
  return 0;
}

/** The indexes a pick for `wanted` may return; [-1] when no track is in the language. */
function allowedPicks(tracks: readonly IndexedTrack[], wanted: string): number[] {
  const matches = tracks
    .map((track) => ({ track, rank: languageRank(track.language, wanted) }))
    .filter((match) => match.rank >= 0);
  if (matches.length === 0) return [-1];
  const bestRank = Math.min(...matches.map((match) => match.rank));
  const sameRank = matches.filter((match) => match.rank === bestRank).map((m) => m.track);
  const bestTiers = sameRank.map(tiers).reduce((a, b) => (compareTiers(b, a) < 0 ? b : a));
  return sameRank
    .filter((track) => compareTiers(tiers(track), bestTiers) === 0)
    .map((track) => track.index);
}

// ---- Histories ----------------------------------------------------------------

const track = fc.record({
  language: fc.constantFrom(...SPELLINGS),
  codec: fc.constantFrom(...CODECS),
  source: fc.constantFrom(...SOURCES, null),
  forced: fc.boolean(),
  hearingImpaired: fc.boolean(),
  burnInOnly: fc.boolean(),
});
const tracks = fc.array(track, { maxLength: 6 });

/**
 * A track as the plan carries it. Callers number tracks from 0 (the detail
 * page uses list positions), so 0 is a real index; spacing them out keeps an
 * index from being mistaken for a position.
 */
interface IndexedTrack extends Track {
  index: number;
}
const withIndexes = (list: readonly Track[]): IndexedTrack[] =>
  list.map((item, position) => ({ ...item, index: 3 * position }));

/** What a call returned, or the error it threw: a throw is an observation the check rejects. */
function outcome<T>(call: () => T): T | { threw: string } {
  try {
    return call();
  } catch (error) {
    return { threw: String(error) };
  }
}

/** The player's track object for a model track. */
function playerTrack(item: IndexedTrack): PlayerSubtitleInfo {
  return {
    index: item.index,
    language: item.language,
    codec: item.codec,
    label: "",
    url: "",
    ...(item.source === null ? {} : { source: item.source }),
    ...(item.forced ? { forced: true } : {}),
    ...(item.hearingImpaired ? { hearing_impaired: true } : {}),
    ...(item.burnInOnly ? { burn_in_only: true } : {}),
  };
}

const plain = (language: string, overrides: Partial<Track> = {}): Track => ({
  language,
  codec: "subrip",
  source: "embedded",
  forced: false,
  hearingImpaired: false,
  burnInOnly: false,
  ...overrides,
});

// ---- Law 1: ranking ----------------------------------------------------------

const RANKING = "language rank, then tiers";

const rankingHistory = fc.record({ tracks, wanted: fc.constantFrom(...SPELLINGS) });
type RankingHistory = typeof rankingHistory extends fc.Arbitrary<infer T> ? T : never;
type RankingPlan = { tracks: IndexedTrack[]; wanted: string };

/** Which ranking decision a history needs: the rank or tier that separates the top two candidates. */
function rankingStates(plan: RankingPlan): string[] {
  const matches = plan.tracks
    .map((item) => ({ item, rank: languageRank(item.language, plan.wanted) }))
    .filter((match) => match.rank >= 0);
  if (matches.length === 0) return ["no track in the language"];
  const states: string[] = [];
  const ranks = new Set(matches.map((match) => match.rank));
  if (ranks.has(0) && ranks.has(1)) states.push("exact tag over bare language");
  if (ranks.has(1) && ranks.has(2)) states.push("bare language over variant");
  const bestRank = Math.min(...ranks);
  const best = matches.filter((match) => match.rank === bestRank).map((m) => m.item);
  if (best.length > 0 && best.every(needsBurnIn)) states.push("burn-in is the only match");
  const tied = (tier: number) =>
    best.some((a) =>
      best.some((b) => {
        const ta = tiers(a);
        const tb = tiers(b);
        return ta.slice(0, tier).every((v, i) => v === tb[i]) && ta[tier] !== tb[tier];
      }),
    );
  if (tied(3)) states.push("text over image");
  if (tied(4)) states.push("source breaks the tie");
  if (tied(1)) states.push("forced against full dialogue");
  return states;
}

oracleProperty({
  id: "subtitle-ranking",
  owns: ["src/player/utils/subtitleSort.ts#findPreferredSubtitleIndex"],
  // The language and tier checks skip work a slower ranking would repeat.
  work: { ratio: 1 },
  law: {
    statement:
      "For every track list and wanted language, findPreferredSubtitleIndex returns the index of a track at the best language rank (exact tag, then bare language, then another variant) and, among those, at the best tiers (no burn-in, then full dialogue, then plain over SDH, then text over image, then embedded, external, downloaded), or -1 when no track is in the language.",
    authority:
      "subtitleSort.ts doc comments on trackPriority ('Each tier only breaks ties in the one before it') and findPreferredSubtitleIndex ('exact tag, then bare language, then another variant'); subtitleCodecs.ts subtitleNeedsBurnIn for which tracks burn in.",
    limits:
      "Tracks tied on every rank and tier may come back in any order. Languages are a fixed table of spellings; nb and no are left out.",
  },
  histories: {
    arbitrary: rankingHistory,
    runs: 100,
    fixedSeeds: [1],
    states: [
      "exact tag over bare language",
      "bare language over variant",
      "burn-in is the only match",
      "text over image",
      "source breaks the tie",
      "forced against full dialogue",
      "no track in the language",
    ],
    constructed: [
      {
        name: "exact, bare and variant English",
        enters: ["exact tag over bare language", "bare language over variant"],
        build: (): RankingHistory => ({
          tracks: [plain("en_GB"), plain("eng"), plain("en-US", { forced: true })],
          wanted: "en-US",
        }),
      },
      {
        name: "only a DVD bitmap in French",
        enters: ["burn-in is the only match"],
        build: (): RankingHistory => ({
          tracks: [plain("en"), plain("fre", { codec: "dvd_subtitle" })],
          wanted: "fra",
        }),
      },
      {
        name: "embedded PGS before text",
        enters: ["text over image"],
        build: (): RankingHistory => ({
          tracks: [plain("en", { codec: "hdmv_pgs_subtitle" }), plain("eng", { source: null })],
          wanted: "en",
        }),
      },
      {
        name: "external and downloaded twins",
        enters: ["source breaks the tie"],
        build: (): RankingHistory => ({
          tracks: [
            plain("pt-BR", { source: "downloaded" }),
            plain("pt-br", { source: "external" }),
          ],
          wanted: "pt-BR",
        }),
      },
      {
        name: "forced embedded against full external",
        enters: ["forced against full dialogue"],
        build: (): RankingHistory => ({
          tracks: [plain("chi", { forced: true }), plain("zh", { source: "external" })],
          wanted: "zh",
        }),
      },
      {
        name: "nothing in Hebrew",
        enters: ["no track in the language"],
        build: (base): RankingHistory => ({
          tracks: base.tracks.filter((t) => !["iw", "he"].includes(t.language)),
          wanted: "iw",
        }),
      },
    ],
  },
  resolve: (history): RankingPlan => ({
    tracks: withIndexes(history.tracks),
    wanted: history.wanted,
  }),
  reached: (plan) => rankingStates(plan),
  model: (plan) => allowedPicks(plan.tracks, plan.wanted),
  driver: (plan, observe) => {
    observe(
      "pick",
      outcome(() => findPreferredSubtitleIndex(plan.tracks.map(playerTrack), plan.wanted)),
    );
  },
  check: (_plan, observations, allowed) => {
    const pick = observations[0]?.value;
    return allowed.includes(pick as number)
      ? pass
      : violation("pick", "the pick is not a best-ranked track", RANKING, {
          actual: pick,
          expected: allowed,
        });
  },
  calibrations: [
    {
      name: "the bare track instead of the exact one",
      law: RANKING,
      history: { constructed: "exact, bare and variant English" },
      corrupt: (trace, plan) =>
        trace.map(
          (o): Observation => ({ checkpoint: o.checkpoint, value: plan.tracks[1]?.index ?? null }),
        ),
    },
    {
      name: "the downloaded twin",
      law: RANKING,
      history: { constructed: "external and downloaded twins" },
      corrupt: (trace, plan) =>
        trace.map(
          (o): Observation => ({ checkpoint: o.checkpoint, value: plan.tracks[0]?.index ?? null }),
        ),
    },
  ],
});

// ---- Law 2: modes ----------------------------------------------------------------

const MODES = "Off, Auto and Always";

const modeHistory = fc.record({
  mode: fc.constantFrom<SubtitleMode>("off", "auto", "always"),
  tracks,
  preferredLanguage: fc.constantFrom(null, ...SPELLINGS),
  audioLanguage: fc.constantFrom(null, ...SPELLINGS),
  showForcedSubtitles: fc.boolean(),
});
type ModeHistory = typeof modeHistory extends fc.Arbitrary<infer T> ? T : never;
type ModePlan = Omit<ModeHistory, "tracks"> & { tracks: IndexedTrack[] };

/** The branch of the documented rules a history takes. */
function modeBranch(plan: ModePlan): string {
  if (plan.tracks.length === 0) return "no tracks";
  const audio = LANGUAGE[plan.audioLanguage ?? ""] ?? null;
  if (plan.mode === "off") return "off";
  if (plan.mode === "always") return "always";
  if (plan.preferredLanguage === "") return "auto, no subtitles chosen";
  const wanted = LANGUAGE[plan.preferredLanguage ?? ""] ?? null;
  if (!wanted) return "auto, no subtitle language";
  if (!audio) return "auto, unknown audio";
  return baseLanguage(audio) === baseLanguage(wanted)
    ? "auto, audio in the subtitle language"
    : "auto, other audio";
}

/** What the rules allow: the best track, of the forced tracks or of all of them, or null. */
function allowedSelections(plan: ModePlan): Array<number | null> {
  const audio = plan.audioLanguage;
  const asNull = (picks: number[]) => picks.map((pick) => (pick === -1 ? null : pick));
  // Forced subtitles show the forced track in the language that is spoken.
  const forcedForAudio = () =>
    plan.showForcedSubtitles && audio !== null && LANGUAGE[audio]
      ? asNull(
          allowedPicks(
            plan.tracks.filter((item) => item.forced),
            audio,
          ),
        )
      : [null];
  const bestInSubtitleLanguage = () =>
    plan.preferredLanguage ? asNull(allowedPicks(plan.tracks, plan.preferredLanguage)) : [null];
  switch (modeBranch(plan)) {
    case "no tracks":
    case "auto, no subtitles chosen":
      return [null];
    case "off":
    case "auto, no subtitle language":
    case "auto, audio in the subtitle language":
      return forcedForAudio();
    default:
      // always, auto with unknown audio, auto with other audio
      return bestInSubtitleLanguage();
  }
}

const BRANCHES = [
  "no tracks",
  "off",
  "always",
  "auto, no subtitles chosen",
  "auto, no subtitle language",
  "auto, unknown audio",
  "auto, audio in the subtitle language",
  "auto, other audio",
];

const englishFile: Track[] = [
  plain("eng"),
  plain("en", { forced: true, source: "external" }),
  plain("fre", { hearingImpaired: true }),
];

oracleProperty({
  id: "subtitle-modes",
  owns: ["src/player/utils/subtitleSort.ts#resolveSubtitleAutoSelect"],
  // Empty lists and the "no subtitles" choice return before any ranking.
  work: { ratio: 1 },
  law: {
    statement:
      "For every track list, mode, subtitle and audio language and forced setting, with no remembered track, resolveSubtitleAutoSelect returns the best track by the ranking law of the subtitle language (Always; Auto when the audio is unknown or in another language), the best forced track in the audio's language when forced subtitles are on (Off; Auto with no subtitle language or with audio already in it), or null (no tracks, no match, or Auto with subtitles chosen off).",
    authority:
      "subtitleSort.ts resolveSubtitleAutoSelect doc comment ('audio already in the subtitle language needs no full subtitles (only its forced track, when forced subtitles are on)', 'Unknown audio never counts as a match'); SubtitleAutoSelectOptions.preferredLanguage ('\"\" for \"no subtitles\"'); settings manifest playback.show_forced_subtitles ('Show subtitles for foreign-language dialogue even when subtitles are off').",
    limits:
      "No remembered track (preferredTrackSignature) is generated. Audio and subtitle languages are compared by base language.",
  },
  histories: {
    arbitrary: modeHistory,
    runs: 100,
    fixedSeeds: [1],
    states: BRANCHES,
    constructed: [
      {
        name: "no tracks",
        enters: ["no tracks"],
        build: (base): ModeHistory => ({ ...base, tracks: [] }),
      },
      {
        name: "off shows the forced English track",
        enters: ["off"],
        build: (): ModeHistory => ({
          mode: "off",
          tracks: englishFile,
          preferredLanguage: "fr",
          audioLanguage: "en",
          showForcedSubtitles: true,
        }),
      },
      {
        name: "always shows French SDH",
        enters: ["always"],
        build: (): ModeHistory => ({
          mode: "always",
          tracks: englishFile,
          preferredLanguage: "fra",
          audioLanguage: "fr",
          showForcedSubtitles: false,
        }),
      },
      {
        name: "auto with subtitles chosen off",
        enters: ["auto, no subtitles chosen"],
        build: (): ModeHistory => ({
          mode: "auto",
          tracks: englishFile,
          preferredLanguage: "",
          audioLanguage: "fr",
          showForcedSubtitles: true,
        }),
      },
      {
        name: "auto with subtitles chosen off over English audio",
        enters: ["auto, no subtitles chosen"],
        build: (): ModeHistory => ({
          mode: "auto",
          tracks: englishFile,
          preferredLanguage: "",
          audioLanguage: "en",
          showForcedSubtitles: true,
        }),
      },
      {
        name: "auto with no subtitle language",
        enters: ["auto, no subtitle language"],
        build: (): ModeHistory => ({
          mode: "auto",
          tracks: englishFile,
          preferredLanguage: null,
          audioLanguage: "eng",
          showForcedSubtitles: true,
        }),
      },
      {
        name: "auto with the original-language choice",
        enters: ["auto, no subtitle language"],
        build: (): ModeHistory => ({
          mode: "auto",
          tracks: englishFile,
          preferredLanguage: "original",
          audioLanguage: "eng",
          showForcedSubtitles: true,
        }),
      },
      {
        name: "always with the best track first",
        enters: ["always"],
        build: (): ModeHistory => ({
          mode: "always",
          tracks: englishFile,
          preferredLanguage: "en",
          audioLanguage: null,
          showForcedSubtitles: false,
        }),
      },
      {
        name: "auto with unknown audio",
        enters: ["auto, unknown audio"],
        build: (): ModeHistory => ({
          mode: "auto",
          tracks: englishFile,
          preferredLanguage: "en",
          audioLanguage: "und",
          showForcedSubtitles: true,
        }),
      },
      {
        name: "auto with English audio and English subtitles",
        enters: ["auto, audio in the subtitle language"],
        build: (): ModeHistory => ({
          mode: "auto",
          tracks: englishFile,
          preferredLanguage: "en-US",
          audioLanguage: "eng",
          showForcedSubtitles: true,
        }),
      },
      {
        name: "auto with French audio and English subtitles",
        enters: ["auto, other audio"],
        build: (): ModeHistory => ({
          mode: "auto",
          tracks: englishFile,
          preferredLanguage: "en",
          audioLanguage: "fre",
          showForcedSubtitles: true,
        }),
      },
    ],
  },
  resolve: (history): ModePlan => ({ ...history, tracks: withIndexes(history.tracks) }),
  reached: (plan) => [modeBranch(plan)],
  model: (plan) => allowedSelections(plan),
  driver: (plan, observe) => {
    observe(
      "selection",
      outcome(() =>
        resolveSubtitleAutoSelect({
          mode: plan.mode,
          tracks: plan.tracks.map(playerTrack),
          preferredLanguage: plan.preferredLanguage,
          audioLanguage: plan.audioLanguage,
          showForcedSubtitles: plan.showForcedSubtitles,
        }),
      ),
    );
  },
  check: (_plan, observations, allowed) => {
    const selection = observations[0]?.value;
    return allowed.includes(selection as number | null)
      ? pass
      : violation("selection", "the selection is not what the mode's rule picks", MODES, {
          actual: selection,
          expected: allowed,
        });
  },
  calibrations: [
    {
      name: "full English over English audio",
      law: MODES,
      history: { constructed: "auto with English audio and English subtitles" },
      corrupt: (trace, plan) =>
        trace.map(
          (o): Observation => ({ checkpoint: o.checkpoint, value: plan.tracks[0]?.index ?? null }),
        ),
    },
    {
      name: "nothing for French audio",
      law: MODES,
      history: { constructed: "auto with French audio and English subtitles" },
      corrupt: (trace) =>
        trace.map((o): Observation => ({ checkpoint: o.checkpoint, value: null })),
    },
  ],
});

// ---- Law 3: source order ---------------------------------------------------------

const SOURCE_ORDER = "embedded, external, downloaded";

oracleProperty({
  id: "subtitle-source-order",
  owns: ["src/player/utils/subtitleSort.ts#sortSubtitlesBySource"],
  law: {
    statement:
      "For every track list, sortSubtitlesBySource returns the same tracks with every embedded track (or one with no source) before every external track, and every external track before every downloaded one, and leaves its input unchanged.",
    authority:
      "subtitleSort.ts sortSubtitlesBySource doc comment: 'Sort subtitle tracks: embedded first, then external, then downloaded.'",
    limits: "The order of tracks from the same source is not promised, so it is not checked.",
  },
  histories: {
    arbitrary: tracks,
    runs: 100,
    fixedSeeds: [1],
    states: ["all three sources"],
    constructed: [
      {
        name: "downloaded, external, embedded",
        enters: ["all three sources"],
        build: (): Track[] => [
          plain("en", { source: "downloaded" }),
          plain("en", { source: "external" }),
          plain("en", { source: null }),
        ],
      },
    ],
  },
  resolve: (history) => withIndexes(history),
  reached: (plan) =>
    new Set(plan.map(sourceOrder)).size === SOURCES.length ? ["all three sources"] : [],
  model: (plan) => ({
    indexes: plan.map((item) => item.index).sort((a, b) => a - b),
    input: plan.map((item) => item.index),
  }),
  driver: (plan, observe) => {
    const input = plan.map(playerTrack);
    const sorted = outcome(() => sortSubtitlesBySource(input));
    observe(
      "sorted",
      Array.isArray(sorted)
        ? sorted.map((item) => ({ index: item.index, source: item.source ?? "embedded" }))
        : sorted,
    );
    observe(
      "input",
      input.map((item) => item.index),
    );
  },
  check: (_plan, observations, expected) => {
    const observed = observations[0]?.value;
    if (!Array.isArray(observed)) {
      return violation("sorted", "the sort threw", SOURCE_ORDER, {
        actual: observed,
        expected: "a sorted list",
      });
    }
    const sorted = observed as Array<{ index: number; source: string }>;
    const order = sorted.map((item) => SOURCES.indexOf(item.source as (typeof SOURCES)[number]));
    const outOfOrder = order.findIndex((value, i) => i > 0 && value < (order[i - 1] ?? 0));
    if (outOfOrder >= 0) {
      return violation("sorted", `track ${outOfOrder} is out of source order`, SOURCE_ORDER, {
        actual: sorted,
        expected: "embedded, then external, then downloaded",
      });
    }
    return (
      differs(
        "sorted",
        SOURCE_ORDER,
        sorted.map((item) => item.index).sort((a, b) => a - b),
        expected.indexes,
        "the sorted list does not hold the same tracks",
      ) ??
      differs("input", SOURCE_ORDER, observations[1]?.value, expected.input) ??
      pass
    );
  },
  calibrations: [
    {
      name: "downloaded first",
      law: SOURCE_ORDER,
      history: { constructed: "downloaded, external, embedded" },
      corrupt: (trace) =>
        trace.map(
          (o): Observation =>
            o.checkpoint === "sorted"
              ? {
                  checkpoint: o.checkpoint,
                  value: [...(o.value as Array<{ source: string }>)].reverse(),
                }
              : o,
        ),
    },
  ],
});
