import { Pencil } from "lucide-react";
import type { ReactNode } from "react";

import type { AdminTvGuideSource, AdminTvSourceChannel } from "@/api/v2/adminTvLive";
import { BulkSelectionCheckbox } from "@/components/BulkSelectionCheckbox";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { codecName } from "@/components/tv/livePlaybackText";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Switch } from "@/components/ui/switch";
import { useT } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";
import { cn } from "@/lib/utils";

import { LIST_CELL, LIST_HEAD_ROW, LIST_PANEL, LIST_ROW } from "../channelListLayout";
import { NO_NUMBER } from "../tvText";
import { GuidePicker } from "./GuidePicker";
import { hasGuide } from "./liveLogic";
import { matchReason, matchText } from "./liveText";

const TABLE = `${LIST_PANEL} @min-[48rem]/channels:grid-cols-[0.25rem_1.25rem_fit-content(5rem)_minmax(0,1.6fr)_minmax(0,1fr)_auto_auto_0.25rem]`;

/** A source's channels, laid out as the admin channel list is. */
export function SourceChannelTable({
  labelledBy,
  busy,
  children,
}: {
  labelledBy: string;
  /** The rows shown are not yet the ones asked for. */
  busy: boolean;
  children: ReactNode;
}) {
  const t = useT();
  return (
    <div
      role="table"
      aria-labelledby={labelledBy}
      aria-busy={busy}
      className={cn(TABLE, busy && "opacity-60")}
    >
      <div role="row" className={LIST_HEAD_ROW}>
        <span role="columnheader" className={LIST_CELL.first}>
          <span className="sr-only">{t("web.admin.tv.channels.column.select")}</span>
        </span>
        <span role="columnheader">
          <span aria-hidden="true">{t("web.admin.tv.channels.column.number")}</span>
          <span className="sr-only">{t("web.admin.tv.channels.column.numberName")}</span>
        </span>
        <span role="columnheader">{t("web.admin.tv.live.channels.column.channel")}</span>
        <span role="columnheader">{t("web.admin.tv.live.channels.column.guide")}</span>
        <span role="columnheader">{t("web.admin.tv.live.channels.column.on")}</span>
        <span role="columnheader">
          <span className="sr-only">{t("web.admin.tv.live.channels.column.edit")}</span>
        </span>
      </div>
      {children}
    </div>
  );
}

/** One channel of a source: chosen, matched to a guide, turned on or off, or edited. */
export function SourceChannelRow({
  channel,
  sourceId,
  goneText,
  guideSources,
  selected,
  busy,
  switching,
  onSelect,
  onMapped,
  onSwitch,
  onEdit,
}: {
  channel: AdminTvSourceChannel;
  /** The source whose list this is. */
  sourceId: string;
  /** Said of a channel the source no longer lists. */
  goneText?: string;
  guideSources: readonly AdminTvGuideSource[];
  selected: boolean;
  /** The row is of the list before the one asked for: nothing is done to it. */
  busy: boolean;
  /** An edit is on its way. */
  switching: boolean;
  /** `extendRange` when Shift was held: every row from the last one ticked. */
  onSelect: (on: boolean, extendRange: boolean) => void;
  onMapped: (written?: AdminTvSourceChannel) => void;
  onSwitch: (on: boolean) => void;
  onEdit: (opener: HTMLElement) => void;
}) {
  const t = useT();
  const reason = matchReason(channel.guide.match);
  return (
    <div role="row" className={LIST_ROW}>
      <span role="cell" className={LIST_CELL.select}>
        <BulkSelectionCheckbox
          label={t("web.admin.tv.live.channels.chooseOne", { name: channel.name })}
          selected={selected}
          disabled={busy}
          onSelectionChange={onSelect}
        />
      </span>
      <span role="cell" className={LIST_CELL.number} title={channel.number ?? undefined}>
        {channel.number ?? NO_NUMBER}
      </span>
      <div role="cell" className={LIST_CELL.channel}>
        <ChannelBadge channel={channel} size="md" className="w-12 @min-[48rem]/channels:w-14" />
        <div className="min-w-0">
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
            <span dir="auto" className="min-w-0 truncate text-sm font-medium" title={channel.name}>
              {channel.name}
            </span>
            {!channel.present ? <Badge variant="outline">{goneText}</Badge> : null}
            {channel.unsupported_reason ? (
              <Badge variant="outline">{t("web.admin.tv.live.channels.unplayable")}</Badge>
            ) : null}
          </div>
          {channel.unsupported_reason ? (
            <div className="text-muted-foreground text-xs">
              <p>
                {t("web.admin.tv.live.channels.codecs", {
                  video: codecName(channel.video_codec) || NO_NUMBER,
                  audio: codecName(channel.audio_codec) || NO_NUMBER,
                })}
              </p>
              <p>
                {channel.unsupported_since
                  ? t("web.admin.tv.live.channels.unplayableSince", {
                      when: formatDateTime(channel.unsupported_since, {
                        dateStyle: "medium",
                        seconds: false,
                      }),
                    })
                  : t("web.admin.tv.live.channels.unplayableBySource")}
              </p>
            </div>
          ) : null}
          {channel.source_group ? (
            <span
              dir="auto"
              className="text-muted-foreground block truncate text-xs"
              title={channel.source_group}
            >
              {channel.source_group}
            </span>
          ) : null}
        </div>
      </div>
      <div role="cell" className={LIST_CELL.type}>
        <GuidePicker
          channel={channel}
          sourceId={sourceId}
          guideSources={guideSources}
          onPicked={onMapped}
          disabled={busy}
        >
          <span
            className={cn("block truncate", hasGuide(channel) && "text-foreground")}
            title={reason ? t(reason) : undefined}
          >
            {t(matchText(channel.guide.match))}
          </span>
          {channel.guide.channel_key ? (
            <span dir="ltr" className="block truncate">
              {channel.guide.channel_key}
            </span>
          ) : null}
        </GuidePicker>
      </div>
      <span role="cell" className={LIST_CELL.status}>
        <Switch
          checked={channel.enabled}
          disabled={switching || busy}
          aria-label={t("web.admin.tv.live.channels.enable", { name: channel.name })}
          onCheckedChange={onSwitch}
        />
      </span>
      <span role="cell" className={LIST_CELL.actions}>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          aria-label={t("web.admin.tv.live.channels.edit", { name: channel.name })}
          title={t("web.admin.tv.live.channels.editShort")}
          disabled={busy}
          onClick={(event) => onEdit(event.currentTarget)}
        >
          <Pencil className="size-3.5" aria-hidden="true" />
        </Button>
      </span>
    </div>
  );
}
