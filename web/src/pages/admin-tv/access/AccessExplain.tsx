import { useState } from "react";

import type {
  AdminTvAccessExplanation,
  AdminTvAccessGrantRef,
  AdminTvAccessRule,
} from "@/api/v2/adminTvAccess";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminTvAccessExplanation } from "@/hooks/queries/admin/tvAccess";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatCount } from "@/lib/numberFormat";

import { LiveOffNotice } from "../live/LiveNotices";
import type { PickerOption } from "./pickerPage";
import { ChannelPicker } from "./accessPickers";
import { useTargetNames, useTargetText } from "./accessText";

/** Mounted only while the profile's access checker is open. */
export function AccessExplain({ userId, profileId }: { userId: string; profileId: string }) {
  const t = useT();
  const [channel, setChannel] = useState<PickerOption | null>(null);
  const read = useAdminTvAccessExplanation({ userId, profileId, channelId: channel?.id });
  return (
    <div className="space-y-3">
      <p className="text-muted-foreground text-sm">{t("web.admin.tv.access.explain.help")}</p>
      {/* The answer is of access alone: while TV is off, nobody can watch whatever it says. */}
      <LiveOffNotice />
      <div className="flex flex-wrap items-end gap-2">
        <ChannelPicker value={channel} onChange={setChannel} />
        {channel && (
          <Button type="button" variant="ghost" onClick={() => setChannel(null)}>
            {t("web.admin.tv.access.explain.noChannel")}
          </Button>
        )}
      </div>
      {read.isFetching ? (
        <Skeleton className="h-12 w-full" />
      ) : read.isError ? (
        <div role="alert" className="space-y-2 text-sm">
          <p className="text-destructive wrap-anywhere">
            {readableErrorText(read.error, t("web.admin.tv.access.explain.failed"))}
          </p>
          <Button type="button" size="sm" variant="outline" onClick={() => void read.refetch()}>
            {t("web.admin.tv.access.explain.run")}
          </Button>
        </div>
      ) : read.data ? (
        <Explanation result={read.data} />
      ) : null}
    </div>
  );
}

/** The reason codes the server sends, each with its words; another is shown as it is. */
const REASONS = [
  "everyone",
  "administrator",
  "allowance",
  "no_allowance",
  "live_not_allowed",
  "not_child",
  "granted",
  "not_granted",
  "unrated",
  "within_ceiling",
  "above_ceiling",
  "nothing_rated",
  "enabled",
  "disabled",
  "not_listed",
  "source_disabled",
  "live_off",
] as const;

/** How each rule's result is drawn: a stop stands out, a rule not reached recedes. */
const RESULT_CLASS: Record<AdminTvAccessRule["result"], string | undefined> = {
  pass: undefined,
  deny: "text-destructive",
  skipped: "text-muted-foreground",
};

function isReason(code: string): code is (typeof REASONS)[number] {
  return (REASONS as readonly string[]).includes(code);
}

function Explanation({ result }: { result: AdminTvAccessExplanation }) {
  const t = useT();
  const label = t("web.tv.title");
  const targetText = useTargetText();
  const refs = result.channel?.rules.flatMap((rule) => rule.via ?? []) ?? result.allowances;
  const { names, ready } = useTargetNames(refs.map((ref) => ref.target));
  const refText = (ref: AdminTvAccessGrantRef) =>
    t(`web.admin.tv.access.explain.via.${ref.subject.kind}`, {
      target: targetText(ref.target, names(ref.target)),
    });
  return (
    <div role="status" className="space-y-3 rounded-xl border p-4 text-sm">
      {result.channel ? (
        <div className="space-y-1">
          <p className="font-medium wrap-anywhere" dir="auto">
            {result.channel.visible
              ? t("web.admin.tv.access.explain.sees", { channel: result.channel.name })
              : t("web.admin.tv.access.explain.doesNotSee", { channel: result.channel.name })}
          </p>
          <ol className="space-y-1">
            {result.channel.rules.map((rule) => (
              <li key={rule.rule} className="flex flex-wrap gap-x-2">
                <span className="font-medium">{t(`web.admin.tv.access.rule.${rule.rule}`)}</span>
                <span className={RESULT_CLASS[rule.result]}>
                  {t(`web.admin.tv.access.result.${rule.result}`)}
                </span>
                {rule.reason ? (
                  <span className="text-muted-foreground">
                    {isReason(rule.reason)
                      ? t(`web.admin.tv.access.reason.${rule.reason}`)
                      : rule.reason}
                  </span>
                ) : null}
                {rule.via && rule.via.length > 0 && ready ? (
                  <span
                    className="text-muted-foreground w-full ps-4 text-xs wrap-anywhere"
                    dir="auto"
                  >
                    {joinList(rule.via.map(refText))}
                  </span>
                ) : null}
              </li>
            ))}
          </ol>
          {result.channel.visible ? (
            <p className="text-muted-foreground text-xs">
              {t("web.admin.tv.access.explain.slots")}
            </p>
          ) : null}
        </div>
      ) : (
        <>
          <p className="font-medium">
            {result.allowed
              ? t("web.admin.tv.access.explain.allowed", {
                  label,
                  count: result.channels,
                  count_text: formatCount(result.channels),
                })
              : t("web.admin.tv.access.explain.notAllowed", { label })}
          </p>
          {result.allowances.length > 0 ? (
            <div className="space-y-1">
              <p className="font-medium">{t("web.admin.tv.access.explain.allowances")}</p>
              {ready ? (
                <ul className="text-muted-foreground list-disc ps-5">
                  {result.allowances.map((ref, i) => (
                    <li key={i} dir="auto" className="wrap-anywhere">
                      {refText(ref)}
                    </li>
                  ))}
                </ul>
              ) : (
                <Skeleton className="h-4 w-48" />
              )}
            </div>
          ) : null}
          {result.user.administrator && <p>{t("web.admin.tv.access.explain.administrator")}</p>}
        </>
      )}
    </div>
  );
}
