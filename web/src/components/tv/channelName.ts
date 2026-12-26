import type { TVChannel } from "@/api/v2/tv";
import type { Translate } from "@/i18n";
import { leadingInitials } from "@/lib/text";
import { LIVE_WATCH_PATH } from "@/lib/tv/paths";

/** Punctuation between two facts on one line, not a word to translate. */
export const SEPARATOR = " · ";

/** What a button or link that plays a channel is called: also that it can't, where the channel is marked so. */
export function watchLabel(t: Translate, name: string, unplayable: boolean): string {
  const label = t("web.tv.channel.watch", { channel: name });
  return unplayable ? label + SEPARATOR + t("web.tv.live.unplayable") : label;
}

/** Where a channel plays. */
export function watchHref(channel: Pick<TVChannel, "id">): string {
  return `${LIVE_WATCH_PATH}/${encodeURIComponent(channel.id)}`;
}

/**
 * A channel as one phrase, for labels and titles: its number, when it has
 * one, and its name. Both are the administrator's text, not interface text.
 */
export function channelName(channel: Pick<TVChannel, "number" | "name">): string {
  return channel.number ? `${channel.number} ${channel.name}` : channel.name;
}

// A word: letters and digits, with the marks and joiners that belong to them.
const WORD = /[\p{L}\p{N}][\p{L}\p{N}\p{M}\u200D]*/u;
const WORDS = new RegExp(WORD.source, "gu");
/** Each opening bracket and the one that closes it. */
const BRACKETS: Record<string, string> = {
  "(": ")",
  "[": "]",
  "{": "}",
  "<": ">",
  "«": "»",
  "（": "）",
  "【": "】",
  "「": "」",
  "『": "』",
  "〔": "〕",
  "［": "］",
};
/** A tag for quality or a variant of a channel, which says nothing of which channel it is. */
const VARIANT_TAG =
  /^(?:[UFS]?HD|SD|[248]K|HDR(?:10)?|HEVC|H\.?26[45]|(?:480|576|720|1080|2160)[pi]?|\d{2,3}\s?fps|RAW|VIP|BACKUP|\+\s?\d+)$/iu;
/** Two letters and a colon at the start: a region before the name, as in "ZZ: Name". */
const REGION_PREFIX = /^\s*\p{L}{2}\s*:\s*(?=\S)/u;

/** `text` without the bracketed parts it starts with; each bracket closes with its own kind. */
function withoutLeadingBrackets(text: string): string {
  let rest = text.trimStart();
  for (;;) {
    const close = BRACKETS[rest[0] ?? ""];
    if (!close) return rest;
    let depth = 0;
    let end = -1;
    for (let at = 0; at < rest.length; at++) {
      if (rest[at] === rest[0]) depth += 1;
      else if (rest[at] === close && --depth === 0) {
        end = at;
        break;
      }
    }
    // A bracket that never closes is not a bracketed part.
    if (end < 0) return rest;
    rest = rest.slice(end + 1).trimStart();
  }
}

/**
 * The part of a channel's name that tells it from its neighbours. A source
 * often puts the same thing on every channel: a group before a "|", a
 * bracketed tag at the start, a two-letter region before a colon, a quality
 * tag after a "|". Of the pieces between bars, those at the end that are
 * only a bracketed part or such a tag are set aside, and the last of what
 * is left is the channel: "ZZ | Daily News | HD" is "Daily News". A name
 * that is nothing but such parts keeps them: they are all there is.
 */
function distinguishingPart(name: string): string {
  const pieces = name.split("|").filter((piece) => WORD.test(piece));
  while (pieces.length > 1) {
    const last = pieces.at(-1)!.trim();
    if (WORD.test(withoutLeadingBrackets(last)) && !VARIANT_TAG.test(last)) break;
    pieces.pop();
  }
  const part = pieces.at(-1) ?? "";
  const unbracketed = withoutLeadingBrackets(part);
  const rest = WORD.test(unbracketed) ? unbracketed : part;
  const named = rest.replace(REGION_PREFIX, "");
  return WORD.test(named) ? named : rest;
}

/**
 * The initials a channel's tile shows in place of a logo: the first letter
 * or digit of each of the first two words of the name's distinguishing part,
 * or the first two of its only word. Punctuation and brackets are never
 * initials: "(ABC 12) | Nature Hour" is "NH". Every place that draws a
 * channel's tile uses this, so a channel looks the same everywhere.
 */
export function channelMonogram(name: string): string {
  const words = distinguishingPart(name).match(WORDS) ?? [];
  const letters =
    words.length > 1
      ? leadingInitials(words[0]!, 1) + leadingInitials(words[1]!, 1)
      : leadingInitials(words[0] ?? "", 2);
  return letters || "?";
}
