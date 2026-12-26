import type { PersonalCreate, PersonalRule } from "@/api/v2/personalChannelEditor";
import type { PersonalChannel } from "@/api/v2/personalChannels";
import { V2ProblemError } from "@/api/v2/request";
import { collectionRefKey } from "@/lib/homeRows/collectionList";
import { randomUUID } from "@/lib/uuid";
import { wasRefused } from "@/pages/admin-tv/channelBulk";
import { presetStart, type ChannelPreset } from "@/pages/admin-tv/channelPresets";
import {
  draftFromSchedule,
  randomSeed,
  repeatsOneOrder,
  wireRule,
  type RuleDraft,
} from "@/pages/admin-tv/channelRule";

export type ChannelSeed = { id: string; title: string; personal: boolean };

export interface ChannelDraft {
  name: string;
  rule: RuleDraft;
  requestId: string;
  seed: number;
}

// Once a response is lost, a refusal before the server checks the request ID
// (for example, a rate limit) says nothing about the earlier commit.
export function keepSubmittedCreate(error: unknown, retrying: boolean) {
  if (!retrying) return !wasRefused(error);
  return !(error instanceof V2ProblemError && [404, 409, 422].includes(error.status));
}

// The shared controls count all collections together. Never let a personal ID
// and a server ID with the same spelling shadow one another.
export function collectionKey(id: string, personal: boolean) {
  return collectionRefKey({ id, source: personal ? "user" : "library" });
}

export function collectionSource(key: string) {
  const split = key.indexOf(":");
  return {
    kind: key.startsWith("user:")
      ? ("personal_collection" as const)
      : ("library_collection" as const),
    id: key.slice(split + 1),
  };
}

export function newChannelDraft(
  preset?: ChannelPreset,
  collection?: ChannelSeed,
  channel?: PersonalChannel,
): ChannelDraft {
  const stored = channel?.schedule_rule;
  const rule = stored
    ? draftFromSchedule(stored, repeatsOneOrder(stored))
    : presetStart(preset).rule;
  if (stored) {
    rule.collectionIds = [
      ...(stored.sources?.library_collection_ids ?? []).map((id) => collectionKey(id, false)),
      ...(stored.sources?.personal_collection_ids ?? []).map((id) => collectionKey(id, true)),
    ];
  } else if (collection) {
    rule.collectionIds = [collectionKey(collection.id, collection.personal)];
  }
  return {
    name: channel?.name ?? collection?.title ?? "",
    rule,
    requestId: randomUUID(),
    seed: stored?.seed ?? randomSeed(),
  };
}

export function personalBody(draft: ChannelDraft): PersonalCreate {
  const { sources, ...shared } = wireRule(draft.rule);
  const library: string[] = [];
  const personal: string[] = [];
  for (const key of draft.rule.collectionIds) {
    const { kind, id } = collectionSource(key);
    (kind === "personal_collection" ? personal : library).push(id);
  }
  const rule: PersonalRule = {
    ...shared,
    seed: draft.rule.seed ?? draft.seed,
    ...(sources
      ? {
          sources: {
            ...(sources.series_ids ? { series_ids: sources.series_ids } : {}),
            ...(sources.match ? { match: sources.match } : {}),
            ...(library.length ? { library_collection_ids: library } : {}),
            ...(personal.length ? { personal_collection_ids: personal } : {}),
          },
        }
      : {}),
  };
  return { request_id: draft.requestId, name: draft.name.trim(), schedule_rule: rule };
}
