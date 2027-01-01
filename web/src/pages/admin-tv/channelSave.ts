/**
 * One save of the channel builder. The page has one Save. A new channel is
 * created with its rule and its TV collections in one request; an existing
 * one has a write for each part (its details, its rule, its collections, its
 * logo), each under the validator the write before it answered. This runs the writes a
 * save needs, in order, and reports each one that lands, so the page always
 * holds the channel as the server last answered it: when a later write is
 * refused, what was saved before it stays saved and only the rest is still
 * unsaved.
 */
import {
  createAdminTvChannel,
  deleteAdminTvChannelLogo,
  getAdminTvChannel,
  putAdminTvChannelLogo,
  putAdminTvScheduleRule,
  replaceAdminTvChannelCollections,
  updateAdminTvChannel,
  type AdminTvChannel,
  type AdminTvChannelCreate,
  type AdminTvChannelPatch,
  type AdminTvScheduleRuleBody,
  type AdminTvWarning,
  type ChannelImage,
  type Guarded,
  type TvChannelWrite,
} from "@/api/v2/adminTv";
import type { AdminAuthority } from "@/api/v2/adminAuthority";

import { sameArtwork } from "./logoDraft";

export type ChannelSaveStep = "create" | "details" | "rule" | "collections" | "logo" | "screenLogo";

export interface ChannelSavePlan {
  /**
   * A new channel: its identity, with its rule and its TV collections when it
   * has them, stored together or not at all. Without it the save edits `start`.
   */
  create?: AdminTvChannelCreate;
  /** What changed of an existing channel's details. */
  patch?: AdminTvChannelPatch;
  /** The rule to store, when what an existing channel plays changed. */
  rule?: AdminTvScheduleRuleBody;
  /** The program on air to end for the new rule's first one, and whoever is watching it. */
  replaceProgramId?: string;
  /**
   * What this admin changed of the TV collections an existing channel is in:
   * the ones ticked and the ones unticked since the page read them. The set
   * is written whole and has no validator, so it is read again first and only
   * these changes are applied to it: a membership someone else added or took
   * away meanwhile stays as they left it.
   */
  collections?: { add: string[]; remove: string[] };
  /** A new logo image, or "remove". */
  logo?: Blob | "remove";
  /** The same for the image that shows over the picture in place of the logo. */
  screenLogo?: Blob | "remove";
}

/** A set as it now stands, with one admin's additions and removals applied to it. */
export function applySetChange(
  now: readonly string[],
  change: { add: readonly string[]; remove: readonly string[] },
): string[] {
  const removed = new Set(change.remove);
  const kept = new Set(now.filter((id) => !removed.has(id)));
  for (const id of change.add) kept.add(id);
  return [...kept];
}

/** What turned `stored` into `draft`: the ids added and the ids taken away. */
export function setChange(stored: readonly string[], draft: readonly string[]) {
  const before = new Set(stored);
  const after = new Set(draft);
  return {
    add: draft.filter((id) => !before.has(id)),
    remove: stored.filter((id) => !after.has(id)),
  };
}

/** A save that stopped at `step`; the writes before it landed. */
export class ChannelSaveError extends Error {
  readonly step: ChannelSaveStep;
  override readonly cause: unknown;
  /**
   * The logo was removed, and the read for the channel's next validator
   * failed: nothing is unsaved, but the channel has to be read again before
   * its next write.
   */
  readonly unread: boolean;

  constructor(step: ChannelSaveStep, cause: unknown, unread = false) {
    super(`Channel save stopped at ${step}`);
    this.name = "ChannelSaveError";
    this.step = step;
    this.cause = cause;
    this.unread = unread;
  }
}

/**
 * Runs the plan's writes and resolves the channel as the last of them left it.
 * `onLanded` is called after each write the server took, with the channel as
 * it then stands and what the writes so far found about its timeline, each
 * once: a write refused later does not take that back. Throws
 * `ChannelSaveError` naming the write that was refused.
 */
export async function saveChannel(
  start: Guarded<AdminTvChannel> | null,
  plan: ChannelSavePlan,
  authority: AdminAuthority,
  onLanded: (
    channel: Guarded<AdminTvChannel>,
    step: ChannelSaveStep,
    warnings: AdminTvWarning[],
  ) => void,
): Promise<Guarded<AdminTvChannel>> {
  let current = start;
  const warnings = new Set<AdminTvWarning>();
  const noted = (write: TvChannelWrite) => {
    write.warnings.forEach((warning) => warnings.add(warning));
    return write.channel;
  };
  const landed = (channel: Guarded<AdminTvChannel>, step: ChannelSaveStep) => {
    current = channel;
    onLanded(channel, step, [...warnings]);
  };
  const run = async (step: ChannelSaveStep, write: () => Promise<void>) => {
    try {
      await write();
    } catch (cause) {
      if (cause instanceof ChannelSaveError) throw cause;
      throw new ChannelSaveError(step, cause);
    }
  };

  if (plan.create) {
    await run("create", async () => {
      landed(noted(await createAdminTvChannel(plan.create!, authority)), "create");
    });
  }
  if (!current) throw new Error("A save needs a channel to edit or one to create.");
  // Enabling builds the schedule immediately. A copy must have the new
  // rule first, and stay off if the server rejects it.
  const { patch, rule } = plan;
  const writeRule = (body: AdminTvScheduleRuleBody) =>
    run("rule", async () => {
      landed(noted(await putAdminTvScheduleRule(current!, body, plan.replaceProgramId)), "rule");
    });
  if (rule && patch?.enabled) await writeRule(rule);
  if (patch && Object.keys(patch).length > 0) {
    await run("details", async () => {
      landed(noted(await updateAdminTvChannel(current!, patch)), "details");
    });
  }
  if (rule && !patch?.enabled) await writeRule(rule);
  if (plan.collections) {
    await run("collections", async () => {
      const before = current!;
      const now = (await getAdminTvChannel(before.value.id, before.profileContext)).value
        .collection_ids;
      const written = await replaceAdminTvChannelCollections(
        before,
        applySetChange(now, plan.collections!),
      );
      // Only the set is taken from the answer: the channel's validator is still
      // the one this page holds, so a change to the channel itself is still caught.
      landed(
        { ...before, value: { ...before.value, collection_ids: written.value.collection_ids } },
        "collections",
      );
    });
  }
  const writeImage = (
    step: "logo" | "screenLogo",
    which: ChannelImage,
    stored: "logo_url" | "on_screen_logo_url",
  ) =>
    run(step, async () => {
      const image = plan[step]!;
      if (image !== "remove") {
        landed(await putAdminTvChannelLogo(current!, image, which), step);
        return;
      }
      // The removal answers no validator: the channel is read again for one.
      const before = current!;
      await deleteAdminTvChannelLogo(before, which);
      const withoutLogo = { ...before, value: { ...before.value, [stored]: undefined } };
      try {
        const latest = await getAdminTvChannel(before.value.id, before.profileContext);
        // An on-screen image another admin changed meanwhile is not this
        // save's to replace: under the old validator its write is refused.
        const imageMoved =
          step === "logo" &&
          plan.screenLogo !== undefined &&
          !sameArtwork(before.value.on_screen_logo_url, latest.value.on_screen_logo_url);
        landed(imageMoved ? withoutLogo : latest, step);
      } catch (cause) {
        landed(withoutLogo, step);
        throw new ChannelSaveError(step, cause, true);
      }
    });
  if (plan.logo) await writeImage("logo", "logo", "logo_url");
  if (plan.screenLogo) await writeImage("screenLogo", "on-screen-logo", "on_screen_logo_url");
  return current;
}
