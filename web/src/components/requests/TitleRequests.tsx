import type { RequestSystemRecord } from "@/api/requestSystem";
import type { RequestActionControls } from "@/hooks/useRequestAction";
import { useT } from "@/i18n";
import { formatSeasonList } from "@/lib/mediaRequests";
import { RequestPhaseBadge } from "./RequestPhaseBadge";
import { RequestRecordActions, RequestRecordDetails } from "./RequestRecordDetails";

/** The requests a title has while a plugin runs them, on the title's own page. */
export function TitleRequests({
  records,
  controls,
}: {
  records: readonly RequestSystemRecord[];
  controls: RequestActionControls;
}) {
  const t = useT();
  if (records.length === 0) return null;
  return (
    <ul
      aria-label={t("web.requests.title")}
      className="divide-border/60 mt-4 max-w-xl divide-y text-start"
    >
      {records.map((record, index) => (
        // Someone else's request has no id.
        <li key={record.id ?? `other-${index}`} className="space-y-2 py-3 first:pt-0">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs">
            <RequestPhaseBadge phase={record.phase} label={record.label} />
            {record.seasons?.length ? <span>{formatSeasonList(record.seasons)}</span> : null}
          </div>
          <RequestRecordDetails record={record} />
          <RequestRecordActions record={record} controls={controls} />
        </li>
      ))}
    </ul>
  );
}
