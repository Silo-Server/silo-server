import { isTvLimitReached, type AdminTvChannel } from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import type { TVChannelColor } from "@/api/v2/tv";
import type { MessageKey, Translate } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";
import { formatCount } from "@/lib/numberFormat";

/** Shown where a channel has no number. */
export const NO_NUMBER = "\u2014";

/** The text for a failed creation: the ceiling in plain words, else the server's answer. */
export function tvCreateErrorText(
  t: Translate,
  error: unknown,
  kind: "channel" | "collection",
): string {
  if (isTvLimitReached(error))
    return t(
      kind === "channel"
        ? "web.admin.tv.channels.limitReached"
        : "web.admin.tv.collections.limitReached",
    );
  return readableErrorText(error, t("web.admin.tv.common.actionFailed"));
}

/**
 * What keeps a live channel out of lineups beside its own switch: its source
 * no longer lists it, or its source is off. Empty when neither does.
 */
export function liveStateText(t: Translate, live: NonNullable<AdminTvChannel["live"]>): string[] {
  return [
    ...(live.present ? [] : [t("web.admin.tv.channels.live.gone")]),
    ...(live.source.enabled ? [] : [t("web.admin.tv.channels.live.sourceOff")]),
  ];
}

/** A channel's stored timeline as short facts: when built, how many titles, how far ahead. */
export function scheduleFacts(t: Translate, channel: AdminTvChannel): string[] {
  if (!channel.schedule_rule) return [t("web.admin.tv.channels.status.noRule")];
  const { built_at, candidate_count, horizon_at } = channel.schedule;
  if (!built_at) return [t("web.admin.tv.channels.status.notBuilt")];
  const when = (value: string) => formatDateTime(value, { dateStyle: "medium", seconds: false });
  return [
    t("web.admin.tv.channels.status.built", { when: when(built_at) }),
    ...(candidate_count !== undefined
      ? [
          t("web.admin.tv.channels.status.matched", {
            count: candidate_count,
            count_text: formatCount(candidate_count),
          }),
        ]
      : []),
    horizon_at
      ? t("web.admin.tv.channels.status.horizon", { when: when(horizon_at) })
      : t("web.admin.tv.channels.status.nothingScheduled"),
  ];
}

/**
 * Moves keyboard focus to a card's heading. A save turns its own button off,
 * which would otherwise drop focus on the page body.
 */
export function focusHeading(id: string) {
  const heading = document.getElementById(id);
  if (!heading) return;
  heading.tabIndex = -1;
  heading.focus();
}

/** The name of each channel color. */
export const COLOR_LABEL: Record<TVChannelColor, MessageKey> = {
  red: "web.admin.tv.channels.color.red",
  orange: "web.admin.tv.channels.color.orange",
  amber: "web.admin.tv.channels.color.amber",
  green: "web.admin.tv.channels.color.green",
  teal: "web.admin.tv.channels.color.teal",
  cyan: "web.admin.tv.channels.color.cyan",
  blue: "web.admin.tv.channels.color.blue",
  indigo: "web.admin.tv.channels.color.indigo",
  purple: "web.admin.tv.channels.color.purple",
  pink: "web.admin.tv.channels.color.pink",
  slate: "web.admin.tv.channels.color.slate",
};
