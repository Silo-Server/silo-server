/**
 * The starting points the New channel dialog offers. Each opens the builder
 * with the rule line or source picker that kind of channel needs already in
 * place, and says which control the admin fills in first.
 */
import type { QueryGroup } from "@/api/types";

import { emptyRuleDraft, type RuleDraft, type TvOrdering } from "./channelRule";

export const CHANNEL_PRESETS = [
  "series",
  "genre",
  "decade",
  "collection",
  "list",
  "person",
  "studio",
  "library",
] as const;
export type ChannelPreset = (typeof CHANNEL_PRESETS)[number];

/** The control a preset sends focus to: the one value left to choose. */
export type PresetFocus = "series" | "collections" | "libraries" | "rule" | "name";

export interface PresetStart {
  rule: RuleDraft;
  focus: PresetFocus;
  /** The collection picker lists the collections synced from a list first. */
  listsFirst: boolean;
}

function withRule(field: string, ordering: TvOrdering): RuleDraft {
  const draft = emptyRuleDraft();
  const group: QueryGroup = { match: "all", rules: [{ field, op: "is", value: "" }] };
  return { ...draft, ordering, filter: { ...draft.filter, groups: [group] } };
}

/** What the builder starts with for a preset; `null` or an unknown one starts blank. */
export function presetStart(preset: string | null | undefined): PresetStart {
  const blank = emptyRuleDraft();
  switch (preset) {
    case "series":
      // One show plays straight through; several take turns, each in order.
      return { rule: { ...blank, ordering: "shuffle_shows" }, focus: "series", listsFirst: false };
    case "genre":
      return { rule: withRule("genre", "shuffle_shows"), focus: "rule", listsFirst: false };
    case "decade":
      return { rule: withRule("decade", "shuffle_shows"), focus: "rule", listsFirst: false };
    case "person":
      return { rule: withRule("actor", "shuffle_shows"), focus: "rule", listsFirst: false };
    case "studio":
      return { rule: withRule("studio", "shuffle_shows"), focus: "rule", listsFirst: false };
    case "collection":
      return {
        rule: { ...blank, ordering: "shuffle_shows" },
        focus: "collections",
        listsFirst: false,
      };
    case "list":
      return {
        rule: { ...blank, ordering: "shuffle_shows" },
        focus: "collections",
        listsFirst: true,
      };
    case "library":
      return { rule: blank, focus: "libraries", listsFirst: false };
    default:
      return { rule: blank, focus: "name", listsFirst: false };
  }
}

/** What the router carries from the dialog to the builder. */
export interface NewChannelState {
  preset?: ChannelPreset;
}

export const NEW_CHANNEL_PATH = "/admin/live/channels/new";
