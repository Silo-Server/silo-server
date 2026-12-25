import { useId } from "react";

import type { AdminTvSettings } from "@/api/v2/adminTv";
import type { AdminTvStreams } from "@/api/v2/adminTvLive";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import { formatTime } from "@/lib/datetime";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { useAdminTvSources, useAdminTvStreams } from "@/pages/admin-tv/live/liveQueries";

import { FieldGroup } from "./FieldGroup";
import { SETTINGS_CONTROL_WIDTH, SettingFieldRow } from "./SettingField";

type TieBreak = NonNullable<AdminTvSettings["live_tie_break"]>;

interface PreviewChannel {
  id: string;
  name: string;
  viewers: number;
  startedAt: string;
}

interface Preview {
  /** Unset for the made-up example. */
  source?: string;
  channels: PreviewChannel[];
  fewest: string;
  oldest: string;
}

/**
 * The first source on which channels tie now, as the server says it: which of
 * them would stop is its answer for either option, never worked out here.
 */
function tiedNow(
  streams: AdminTvStreams | undefined,
  sourceName: (id: string) => string | undefined,
): Preview | undefined {
  for (const first of streams?.first_to_stop ?? []) {
    const source = sourceName(first.source_id);
    if (first.tied_ingest_ids.length < 2 || !source) continue;
    const channels = first.tied_ingest_ids.flatMap((id) => {
      const ingest = streams?.ingests.find((candidate) => candidate.id === id);
      const viewers = (streams?.viewers ?? []).filter((viewer) => viewer.ingest_id === id);
      const name = viewers.find((viewer) => viewer.channel_name)?.channel_name;
      return ingest && name
        ? [{ id, name, viewers: viewers.length, startedAt: ingest.started_at }]
        : [];
    });
    // Every channel named, or the sentence could speak of one that is not shown.
    if (channels.length !== first.tied_ingest_ids.length) continue;
    return {
      source,
      channels,
      fewest: first.fewest_viewers_ingest_id,
      oldest: first.oldest_ingest_id,
    };
  }
  return undefined;
}

export function LiveTieBreak({
  value,
  dirty,
  disabled,
  onChange,
}: {
  value: TieBreak;
  dirty: boolean;
  disabled: boolean;
  onChange: (value: TieBreak) => void;
}) {
  const t = useT();
  const id = useId();
  const streams = useAdminTvStreams();
  const sources = useAdminTvSources();
  const preview: Preview = tiedNow(
    streams.data,
    (sourceId) => sources.data?.find((source) => source.id === sourceId)?.name,
  ) ?? {
    channels: [
      {
        id: "first",
        name: t("web.admin.tv.tieBreak.exampleFirst"),
        viewers: 3,
        startedAt: new Date(2026, 0, 1, 19, 0).toISOString(),
      },
      {
        id: "second",
        name: t("web.admin.tv.tieBreak.exampleSecond"),
        viewers: 1,
        startedAt: new Date(2026, 0, 1, 20, 30).toISOString(),
      },
    ],
    fewest: "second",
    oldest: "first",
  };
  const stopsId = value === "oldest" ? preview.oldest : preview.fewest;
  const stops = preview.channels.find((channel) => channel.id === stopsId);
  const sameViewers = preview.channels.some(
    (channel) => channel.id !== stopsId && channel.viewers === stops?.viewers,
  );
  return (
    <FieldGroup label={t("web.admin.tv.tieBreak.heading")} dirty={dirty}>
      <SettingFieldRow
        label={t("web.admin.tv.tieBreak.label")}
        htmlFor={id}
        dirty={dirty}
        description={t("web.admin.tv.tieBreak.help")}
        descriptionId={id + "-description"}
      >
        <Select
          value={value}
          disabled={disabled}
          onValueChange={(next) => onChange(next === "oldest" ? "oldest" : "fewest_viewers")}
        >
          <SelectTrigger
            id={id}
            className={SETTINGS_CONTROL_WIDTH}
            aria-describedby={id + "-description"}
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent className={TOUCH_TARGETS}>
            <SelectItem value="fewest_viewers">
              {t("web.admin.tv.tieBreak.fewestViewers")}
            </SelectItem>
            <SelectItem value="oldest">{t("web.admin.tv.tieBreak.oldest")}</SelectItem>
          </SelectContent>
        </Select>
      </SettingFieldRow>
      <div className="space-y-3 py-3.5">
        <p className="text-muted-foreground text-[0.8125rem]">
          {preview.source
            ? t("web.admin.tv.tieBreak.preview", { source: preview.source })
            : t("web.admin.tv.tieBreak.example")}
        </p>
        <ul className="grid gap-3 sm:grid-cols-2">
          {preview.channels.map((channel) => (
            <li
              key={channel.id}
              className={cn(
                "border-border bg-background rounded-lg border px-3.5 py-3",
                channel.id === stopsId && "border-destructive/60",
              )}
            >
              <div className="flex items-center justify-between gap-2">
                <span dir="auto" className="min-w-0 truncate text-sm font-medium">
                  {channel.name}
                </span>
                {channel.id === stopsId ? (
                  <span className="text-destructive shrink-0 text-xs font-medium">
                    {t("web.admin.tv.tieBreak.wouldStop")}
                  </span>
                ) : (
                  <span className="text-muted-foreground shrink-0 text-xs">
                    {t("web.admin.tv.tieBreak.keepsPlaying")}
                  </span>
                )}
              </div>
              <p className="text-muted-foreground mt-1 text-[0.8125rem]">
                {t("web.admin.tv.tieBreak.facts", {
                  count: channel.viewers,
                  time: formatTime(channel.startedAt),
                })}
              </p>
            </li>
          ))}
        </ul>
        {stops ? (
          <p className="text-sm" aria-live="polite">
            {value === "oldest"
              ? t("web.admin.tv.tieBreak.whyOldest", { channel: stops.name, count: stops.viewers })
              : sameViewers
                ? t("web.admin.tv.tieBreak.whySame", { channel: stops.name })
                : t("web.admin.tv.tieBreak.whyFewest", { channel: stops.name })}
          </p>
        ) : null}
      </div>
    </FieldGroup>
  );
}
