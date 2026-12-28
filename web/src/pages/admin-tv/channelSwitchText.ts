import type { switchAdminTvChannels } from "@/api/v2/adminTv";
import type { MessageKey, Translate } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";

type Failure = Awaited<ReturnType<typeof switchAdminTvChannels>>["failures"][number];

/** Why a switch of a whole filter left channels as they were. */
const SWITCH_REASON: Record<string, MessageKey> = {
  changed_meanwhile: "web.admin.tv.channels.switch.reason.changedMeanwhile",
  source_gone: "web.admin.tv.channels.switch.reason.sourceGone",
  live_unavailable: "web.admin.tv.channels.switch.reason.liveUnavailable",
  out_of_time: "web.admin.tv.channels.switch.reason.outOfTime",
  error: "web.admin.tv.channels.switch.reason.error",
};

/** What a switch of a whole list left undone for one reason, of one source when it is one's. */
export function switchFailureText(
  t: Translate,
  failure: Failure,
  sources: readonly { id: string; name: string }[] | undefined,
): string {
  const count = { count: failure.count, count_text: formatCount(failure.count) };
  const source = sources?.find((row) => row.id === failure.source_id)?.name;
  const what = source
    ? t("web.admin.tv.channels.switch.notChangedOf", { ...count, source })
    : t("web.admin.tv.channels.switch.notChanged", count);
  return `${what} ${t(SWITCH_REASON[failure.reason] ?? SWITCH_REASON.error!)}`;
}
