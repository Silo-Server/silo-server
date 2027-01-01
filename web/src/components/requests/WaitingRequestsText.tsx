import { numberText, useT } from "@/i18n";

/** How many requests wait for the viewer's decision, as a badge says it after its item's name. */
export function WaitingRequestsText({ count }: { count: number }) {
  const t = useT();
  return (
    <>
      <span aria-hidden="true">{numberText(count)}</span>
      <span className="sr-only">
        {t("web.requests.system.waitingCount", { count, count_text: count })}
      </span>
    </>
  );
}
