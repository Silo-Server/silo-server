import { useQuery } from "@tanstack/react-query";
import { CircleAlert, PauseCircle } from "lucide-react";
import { Link } from "react-router";

import type { AdminTvSource } from "@/api/v2/adminTvLive";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { adminTvKeys, useAdminTvSettings } from "@/hooks/queries/admin/tv";
import { useT, type MessageKey } from "@/i18n";
import { adminSettingsHref } from "@/lib/adminSettingsSearch";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import { useAdminTvGuideSources, useAdminTvSources, useAdminTvStreams } from "./liveQueries";
import { sourceAttention } from "./sourceHealth";
import { counted, guideHeld, guideSourceHref, heldText, sourceHeld, sourceHref } from "./liveText";

/**
 * Says so when nobody can see live channels whatever is set up here: the
 * whole feature is off, or live channels are. Links to the setting.
 */
export function LiveOffNotice() {
  const t = useT();
  const settings = useAdminTvSettings();
  const value = settings.data?.value;
  if (!value || (value.enabled && value.live_enabled)) return null;
  const link = (chunks: React.ReactNode) => (
    <Link className="underline" to={adminSettingsHref("live-tv")}>
      {chunks}
    </Link>
  );
  return (
    <p role="status" className="surface-panel-subtle rounded-xl p-3 text-sm">
      {value.enabled
        ? t("web.admin.tv.live.off.live", { link })
        : t("web.admin.tv.live.off.tv", { label: t("web.tv.title"), link })}
    </p>
  );
}

/**
 * Says so while a channel of the source rests because the source sent a
 * short clip in a loop instead of the channel: what a provider sends an
 * account that has expired or is at its connection limit, which the
 * administrator can act on and the viewers cannot.
 */
export function LiveRepeatingClipNotice({ sourceId }: { sourceId: string }) {
  const t = useT();
  const streams = useAdminTvStreams();
  const sending = (streams.data?.resting ?? []).some(
    (channel) => channel.source_id === sourceId && channel.reason === "repeating_clip",
  );
  if (!sending) return null;
  return (
    <p role="status" className="surface-panel-subtle flex items-start gap-2 rounded-xl p-3 text-sm">
      <PauseCircle aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
      <span>{t("web.admin.tv.live.source.repeatingClip")}</span>
    </p>
  );
}

/**
 * Says so when sources hold a refresh. Nothing applies a held refresh on its
 * own, so the page that lists the sources names each one that holds one,
 * what it read, and links to it, where it can be applied.
 */
export function LiveHeldNotice() {
  const t = useT();
  const sources = useAdminTvSources();
  const guides = useAdminTvGuideSources();
  const held = [
    ...(sources.data ?? []).flatMap((source) => {
      const read = sourceHeld(source);
      return read
        ? [
            {
              id: source.id,
              name: source.name,
              href: sourceHref(source.id),
              text: heldText(t, read, false),
            },
          ]
        : [];
    }),
    ...(guides.data ?? []).flatMap((source) => {
      const read = guideHeld(source);
      return read
        ? [
            {
              id: source.id,
              name: source.name,
              href: guideSourceHref(source.id),
              text: heldText(t, read, true),
            },
          ]
        : [];
    }),
  ];
  if (held.length === 0) return null;
  return (
    <div
      role="status"
      className="border-warning/40 bg-warning/10 space-y-2 rounded-xl border p-3 text-sm"
    >
      <p className="flex items-start gap-2">
        <PauseCircle className="text-warning-label mt-0.5 size-4 shrink-0" aria-hidden="true" />
        <span>{t("web.admin.tv.live.held.noticeTitle", counted(held.length))}</span>
      </p>
      <ul className="space-y-2 ps-6">
        {held.map((item) => (
          <li key={item.id} className="grid gap-0.5">
            <Link to={item.href} dir="auto" className="font-medium underline">
              {item.name}
            </Link>
            <span className="text-muted-foreground text-xs">{item.text}</span>
          </li>
        ))}
      </ul>
    </div>
  );
}

/**
 * Says so where the channels are listed while their sources keep failing:
 * the list shows those channels as on, though what they play may be stale.
 */
export function LiveFailingNotice() {
  const t = useT();
  const sources = useAdminTvSources();
  const failing = (sources.data ?? []).filter((source) => sourceAttention(source) === "failing");
  if (failing.length === 0) return null;
  return (
    <div
      role="status"
      className="border-warning/40 bg-warning/10 flex items-start gap-2 rounded-xl border p-3 text-sm"
    >
      <CircleAlert className="text-warning-label mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <div className="grid min-w-0 gap-1">
        <span>{t("web.admin.tv.live.failing.notice", counted(failing.length))}</span>
        <ul className="flex flex-wrap gap-x-4 gap-y-1">
          {failing.map((source) => (
            <li key={source.id} className="min-w-0">
              <Link to={sourceHref(source.id)} dir="auto" className="font-medium underline">
                {source.name}
              </Link>
            </li>
          ))}
        </ul>
      </div>
    </div>
  );
}

/** Shown in place of the lists on a server whose build has no live channel part. */
export function LiveNotInBuild() {
  const t = useT();
  return (
    <p role="status" className="surface-panel-subtle rounded-2xl p-6 text-sm">
      {t("web.admin.tv.live.off.unavailable")}
    </p>
  );
}

/** How many viewers turning something off would cut off, where that is known. */
type Watching = number | "checking" | "unknown";

/** What the question says for each answer to who is watching. */
type OffTexts = Record<"checking" | "unknown" | "nobody" | "viewers", MessageKey>;

const SOURCE_OFF: OffTexts = {
  checking: "web.admin.tv.live.switch.offPending",
  unknown: "web.admin.tv.live.switch.offUnknown",
  nobody: "web.admin.tv.live.switch.offNone",
  viewers: "web.admin.tv.live.switch.offBody",
};
const ONE_CHANNEL_OFF: OffTexts = {
  checking: "web.admin.tv.live.switch.channelOffPending",
  unknown: "web.admin.tv.live.switch.channelOffUnknown",
  nobody: "web.admin.tv.live.switch.channelOffNone",
  viewers: "web.admin.tv.live.switch.channelOffBody",
};
const CHANNELS_OFF: OffTexts = {
  checking: "web.admin.tv.live.switch.channelsOffPending",
  unknown: "web.admin.tv.live.switch.channelsOffUnknown",
  nobody: "web.admin.tv.live.switch.channelsOffNone",
  viewers: "web.admin.tv.live.switch.channelsOffBody",
};

/**
 * The question asked before live channels are turned off, whatever turns them
 * off. It is drawn as destructive unless it is known that nobody is watching.
 */
function TurnOffDialog({
  watching,
  texts,
  note,
  ...dialog
}: {
  title: string;
  watching: Watching;
  texts: OffTexts;
  /** Said after it, whoever is watching. */
  note?: string;
  pending: boolean;
  disabled?: boolean;
  error?: string | null;
  onConfirm: () => void;
  onClose: () => void;
}) {
  const t = useT();
  const answer =
    typeof watching === "string"
      ? t(texts[watching])
      : t(texts[watching > 0 ? "viewers" : "nobody"], counted(watching));
  const said = note ? `${answer} ${note}` : answer;
  return (
    <ConfirmDialog
      open
      onOpenChange={(open) => (open || dialog.pending ? undefined : dialog.onClose())}
      title={dialog.title}
      description={said}
      confirmLabel={t("web.admin.tv.live.switch.offConfirm")}
      variant={watching === 0 ? "default" : "destructive"}
      isPending={dialog.pending}
      confirmDisabled={dialog.disabled}
      error={dialog.error}
      className={TOUCH_TARGETS}
      onConfirm={(event) => {
        // It stays until the write is answered: a refusal is said in it.
        event.preventDefault();
        dialog.onConfirm();
      }}
    />
  );
}

/**
 * Asks before channels are turned off: how many that is, and how many people
 * are watching one of them now. `useAsksBeforeOff` says when to ask.
 */
export function ChannelsOffConfirm({
  count,
  scope,
  among,
  ...dialog
}: {
  count: number;
  /** What the channels were selected by, or their ids, as a query key. */
  scope: string;
  /** Which of these channels, all being watched now, the selection holds. */
  among: (channelIds: string[], signal: AbortSignal) => Promise<string[]>;
  pending: boolean;
  /** While the count is being read again. */
  disabled?: boolean;
  error?: string | null;
  onConfirm: () => void;
  onClose: () => void;
}) {
  const t = useT();
  const streams = useAdminTvStreams();
  const viewers = (streams.data?.viewers ?? []).filter((viewer) => viewer.state !== "ended");
  const watched = [...new Set(viewers.map((viewer) => viewer.channel_id))].sort();
  const selected = useQuery({
    queryKey: [...adminTvKeys.all(), "live", "watchedAmong", scope, watched],
    queryFn: ({ signal }) => among(watched, signal),
    enabled: watched.length > 0,
    retry: false,
    staleTime: 0,
  });
  const ids = watched.length > 0 ? selected.data : [];
  const watching: Watching =
    streams.isError || selected.isError
      ? "unknown"
      : !streams.isFetchedAfterMount || !ids
        ? "checking"
        : viewers.filter((viewer) => ids.includes(viewer.channel_id)).length;
  return (
    <TurnOffDialog
      {...dialog}
      title={t("web.admin.tv.live.switch.channelsOffTitle", counted(count))}
      watching={watching}
      texts={count === 1 ? ONE_CHANNEL_OFF : CHANNELS_OFF}
      note={count === 1 ? undefined : t("web.admin.tv.live.switch.channelsOffUndo")}
    />
  );
}

/**
 * Asks before a channel source is turned on or off. Turning it on puts every
 * channel of it that is on into the lineup, so it says how many that is.
 * Turning it off ends its streams at once, so it says how many are watching.
 */
export function SourceSwitchConfirm({
  source,
  enabled,
  ...dialog
}: {
  source: AdminTvSource;
  /** What the source would be turned to. */
  enabled: boolean;
  pending: boolean;
  onConfirm: () => void;
  onClose: () => void;
}) {
  return enabled ? (
    <SourceOnConfirm source={source} {...dialog} />
  ) : (
    <SourceOffConfirm source={source} {...dialog} />
  );
}

interface SwitchDialog {
  source: AdminTvSource;
  pending: boolean;
  onConfirm: () => void;
  onClose: () => void;
}

function SourceOffConfirm({ source, ...dialog }: SwitchDialog) {
  const t = useT();
  const streams = useAdminTvStreams();
  const ingests = (streams.data?.ingests ?? []).filter((ingest) => ingest.state !== "ended");
  const byId = new Map(ingests.map((ingest) => [ingest.id, ingest.source_id]));
  const byChannel = new Map(ingests.map((ingest) => [ingest.channel_id, ingest.source_id]));
  let viewers = 0;
  let unknown = streams.isError;
  for (const viewer of streams.data?.viewers ?? []) {
    if (viewer.state === "ended") continue;
    const owner = viewer.ingest_id ? byId.get(viewer.ingest_id) : byChannel.get(viewer.channel_id);
    // A session can appear before its stream. Its source is unknown until then.
    if (!owner) unknown = true;
    else if (owner === source.id) viewers++;
  }
  return (
    <TurnOffDialog
      {...dialog}
      title={t("web.admin.tv.live.switch.offTitle", { name: source.name })}
      watching={unknown ? "unknown" : !streams.isFetchedAfterMount ? "checking" : viewers}
      texts={SOURCE_OFF}
    />
  );
}

function SourceOnConfirm({ source, pending, onConfirm, onClose }: SwitchDialog) {
  const t = useT();
  const listed = useAdminTvSources();
  const current = listed.data?.find((row) => row.id === source.id) ?? source;
  // An enabled channel missing from the source does not return until a later refresh lists it.
  const on = current.present_enabled_count;
  const due = current.removal_due_count;
  const description = listed.isError
    ? t("web.admin.tv.live.switch.onUnknown")
    : on > 0
      ? t("web.admin.tv.live.switch.onBody", counted(on))
      : t(
          current.enabled_count
            ? "web.admin.tv.live.switch.onNoListed"
            : "web.admin.tv.live.switch.onNone",
        );
  const dueText = due > 0 ? " " + t("web.admin.tv.live.switch.onDue", counted(due)) : "";
  return (
    <ConfirmDialog
      open
      onOpenChange={(open) => (open || pending ? undefined : onClose())}
      title={t("web.admin.tv.live.switch.onTitle", { name: source.name })}
      description={description + dueText}
      confirmLabel={t("web.admin.tv.live.switch.onConfirm")}
      isPending={pending}
      className={TOUCH_TARGETS}
      onConfirm={onConfirm}
    />
  );
}
