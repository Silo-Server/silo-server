import type { MessageKey } from "@/i18n";
import type { LiveRefusal } from "@/lib/tv/liveSession";

/** What a channel that did not start says: a heading, what it means, and whether another try can help. */
interface LiveRefusalText {
  title: MessageKey;
  /** None where the page has a wait to tell instead (a channel tried again by itself). */
  detail?: MessageKey;
  retry?: boolean;
}

type Limit = Extract<LiveRefusal, { kind: "stream_limit" }>["limit"];
const NO_STREAM: MessageKey = "web.tv.live.refused.limit.title";
const LIMIT_TEXT: Record<Limit, LiveRefusalText> = {
  source: { title: NO_STREAM, detail: "web.tv.live.refused.limit.source", retry: true },
  server: { title: NO_STREAM, detail: "web.tv.live.refused.limit.server", retry: true },
  account: { title: NO_STREAM, detail: "web.tv.live.refused.limit.account", retry: true },
  // An administrator has to raise it: no other try can help.
  no_live_streams: {
    title: "web.tv.live.refused.noStreams.title",
    detail: "web.tv.live.refused.noStreams.body",
  },
  conversion_limit: {
    title: NO_STREAM,
    detail: "tv.live.refused.limit.conversion_limit",
    retry: true,
  },
  // The server is at its limit here too: it has too much to do.
  conversion_too_slow: {
    title: NO_STREAM,
    detail: "tv.live.refused.limit.conversion_limit",
    retry: true,
  },
  // No stream that comes free would help: it waits for an administrator.
  conversion_off: {
    title: "web.tv.live.refused.unsupported.title",
    detail: "tv.live.refused.limit.conversion_off",
  },
  unknown: { title: NO_STREAM, detail: "web.tv.live.refused.limit.unknown", retry: true },
};

const TEXT: Record<
  Exclude<LiveRefusal["kind"], "stream_limit" | "unavailable">,
  LiveRefusalText
> = {
  unsupported: {
    title: "web.tv.live.refused.unsupported.title",
    detail: "web.tv.live.refused.unsupported.body",
  },
  stopped: {
    title: "web.tv.live.ended.title",
    detail: "web.tv.live.ended.stoppedByAdmin",
    retry: true,
  },
  repeating_clip: {
    title: "web.tv.live.refused.repeatingClip.title",
    detail: "web.tv.live.ended.repeatingClip",
    retry: true,
  },
  // The catalog's own texts for these problems. The first names no address.
  source_refused: { title: "web.tv.live.refused.error.title", detail: "error.tv_source_refused" },
  denied: {
    title: "web.tv.live.refused.error.title",
    detail: "error.permission_denied",
    retry: true,
  },
  unreachable: {
    title: "web.tv.live.refused.unreachable.title",
    detail: "web.tv.live.refused.unreachable.body",
    retry: true,
  },
  disabled: {
    title: "web.tv.live.refused.disabled.title",
    detail: "web.tv.live.refused.disabled.body",
  },
  not_found: {
    title: "web.tv.player.channelGone.title",
    detail: "web.tv.player.channelGone.body",
  },
  error: {
    title: "web.tv.live.refused.error.title",
    detail: "web.tv.live.refused.error.body",
    retry: true,
  },
};

export function liveRefusalText(refusal: LiveRefusal): LiveRefusalText {
  const text = textOf(refusal);
  return refusal.again ? { ...text, retry: true } : text;
}

function textOf(refusal: LiveRefusal): LiveRefusalText {
  if (refusal.kind === "stream_limit") return LIMIT_TEXT[refusal.limit];
  if (refusal.kind !== "unavailable") return TEXT[refusal.kind];
  const title: MessageKey = "web.tv.live.refused.unavailable.title";
  return refusal.retryAtMs === undefined
    ? { title, detail: "web.tv.live.refused.unavailable.gaveUp", retry: true }
    : { title };
}
