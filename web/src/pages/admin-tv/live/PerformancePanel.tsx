import { useState } from "react";
import { Link } from "react-router";
import { toast } from "sonner";

import { putAdminTvChannelDelay, type AdminTvChannelPerformance } from "@/api/v2/adminTvLive";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { useT } from "@/i18n";
import { formatDecimal } from "@/lib/numberFormat";
import { DetailCard } from "@/pages/admin-users/detail/ui";

import { useAdminTvPerformance } from "./liveQueries";

const AUTOMATIC = "automatic";
/** What the server takes is any second from 6 to 30. */
const DELAYS = [6, 10, 15, 20, 30];

/**
 * How live channels have played lately, the worst first: how often viewers'
 * pictures stopped, how unevenly the source sends the channel, and how far
 * behind live its viewers start, which an administrator can set.
 */
export function PerformancePanel({ headingId }: { headingId: string }) {
  const t = useT();
  const performance = useAdminTvPerformance();
  const channels = performance.data?.channels;
  return (
    <DetailCard
      title={t("web.admin.tv.live.performance.title")}
      headingId={headingId}
      description={t("web.admin.tv.live.performance.intro")}
    >
      {performance.isError && !channels ? (
        <div role="alert" className="space-y-2 p-5 text-sm">
          <p>{t("web.admin.tv.live.performance.loadFailed")}</p>
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => void performance.refetch()}
          >
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : !channels ? (
        <Skeleton className="m-5 h-32" />
      ) : channels.length === 0 ? (
        <p className="text-muted-foreground p-5 text-sm">
          {t("web.admin.tv.live.performance.empty")}
        </p>
      ) : (
        <div className="space-y-3">
          <Table aria-labelledby={headingId}>
            <TableHeader>
              <TableRow>
                <TableHead>{t("web.admin.tv.live.performance.channel")}</TableHead>
                <TableHead>{t("web.admin.tv.live.performance.stalls")}</TableHead>
                <TableHead>{t("web.admin.tv.live.performance.gap")}</TableHead>
                <TableHead>{t("web.admin.tv.live.performance.delay")}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {channels.map((channel) => (
                <ChannelRow
                  key={channel.channel_id}
                  channel={channel}
                  onSaved={() => performance.refetch()}
                />
              ))}
            </TableBody>
          </Table>
          <p className="text-muted-foreground max-w-2xl px-5 pb-4 text-[0.8125rem]">
            {t("web.admin.tv.live.performance.help")} {t("web.admin.tv.live.performance.hint")}
          </p>
        </div>
      )}
    </DetailCard>
  );
}

function ChannelRow({
  channel,
  onSaved,
}: {
  channel: AdminTvChannelPerformance;
  onSaved: () => Promise<unknown>;
}) {
  const t = useT();
  const [saving, setSaving] = useState(false);
  const fixed = channel.fixed_delay_seconds;
  const choices =
    fixed === undefined || DELAYS.includes(fixed)
      ? DELAYS
      : [...DELAYS, fixed].sort((a, b) => a - b);

  async function choose(next: string) {
    setSaving(true);
    try {
      await putAdminTvChannelDelay(channel.channel_id, next === AUTOMATIC ? null : Number(next));
      await onSaved();
      toast.success(t("web.admin.tv.live.performance.saved", { channel: channel.channel_name }));
    } catch (err) {
      toast.error(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
    } finally {
      setSaving(false);
    }
  }

  const stalls =
    channel.counted_sessions === 0
      ? t("web.admin.tv.live.performance.notReported")
      : channel.stall_count === 0
        ? t("web.admin.tv.live.performance.noStalls")
        : t("web.admin.tv.live.performance.stallsValue", {
            count: channel.stall_count,
            seconds: formatDecimal(channel.stalled_ms / 1000, 0),
            hours: formatDecimal(Math.max(0.1, channel.counted_watched_seconds / 3600), 1),
          });
  return (
    <TableRow>
      <TableCell className="min-w-40">
        <Link
          to={`/admin/live/channels/${encodeURIComponent(channel.channel_id)}`}
          dir="auto"
          className="font-medium underline-offset-4 hover:underline"
        >
          {[channel.channel_number, channel.channel_name].filter(Boolean).join(" ")}
        </Link>
        <span dir="auto" className="text-muted-foreground block text-xs">
          {channel.source_name}
        </span>
      </TableCell>
      <TableCell className="tabular-nums">{stalls}</TableCell>
      <TableCell className="tabular-nums">
        {channel.gap_seconds
          ? t("web.tv.live.info.seconds", { seconds: formatDecimal(channel.gap_seconds, 1, 0) })
          : t("web.admin.tv.live.performance.noGap")}
      </TableCell>
      <TableCell>
        <Select
          value={fixed === undefined ? AUTOMATIC : String(fixed)}
          disabled={saving}
          onValueChange={(next) => void choose(next)}
        >
          <SelectTrigger
            className="w-52"
            aria-label={t("web.admin.tv.live.performance.delayOf", {
              channel: channel.channel_name,
            })}
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value={AUTOMATIC}>
              {t("web.admin.tv.live.performance.automatic", {
                seconds: formatDecimal(channel.automatic_delay_seconds, 0),
              })}
            </SelectItem>
            {choices.map((seconds) => (
              <SelectItem key={seconds} value={String(seconds)}>
                {t("web.admin.tv.live.performance.fixed", { seconds })}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </TableCell>
    </TableRow>
  );
}
