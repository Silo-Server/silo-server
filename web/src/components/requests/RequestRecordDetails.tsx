import type { RequestSystemPart, RequestSystemRecord } from "@/api/requestSystem";
import { Button } from "@/components/ui/button";
import { Progress } from "@/components/ui/progress";
import type { RequestActionControls } from "@/hooks/useRequestAction";
import { useT, type MessageKey } from "@/i18n";
import { knownPhase, partPercent, type RequestPhase } from "@/lib/requestSystem";
import { cn } from "@/lib/utils";

const PHASE_KEYS: Record<RequestPhase, MessageKey> = {
  waiting: "web.requests.system.phase.waiting",
  working: "web.requests.system.phase.working",
  done: "web.requests.system.phase.done",
  attention: "web.requests.system.phase.attention",
  ended: "web.requests.system.phase.ended",
  removed: "web.requests.system.phase.removed",
};

/** What a request says about itself: its detail, why it stopped, and its parts. */
export function RequestRecordDetails({
  record,
  className,
}: {
  record: RequestSystemRecord;
  className?: string;
}) {
  const t = useT();
  const parts = record.parts ?? [];
  if (!record.detail && !record.reason && parts.length === 0) return null;
  return (
    <div className={cn("min-w-0 space-y-1.5 text-xs leading-snug wrap-anywhere", className)}>
      {record.detail ? (
        <p dir="auto" className="text-muted-foreground">
          {record.detail}
        </p>
      ) : null}
      {record.reason ? (
        <p className={record.phase === "attention" ? "text-destructive" : "text-muted-foreground"}>
          {t("web.requests.hub.reason", { reason: record.reason })}
        </p>
      ) : null}
      {parts.length > 0 ? (
        <ul className="max-w-md space-y-1.5">
          {parts.map((part, index) => (
            <Part key={`${part.label}-${index}`} part={part} />
          ))}
        </ul>
      ) : null}
    </div>
  );
}

function Part({ part }: { part: RequestSystemPart }) {
  const t = useT();
  const percent = partPercent(part);
  const phase = knownPhase(part.phase);
  const state = part.detail || (phase ? t(PHASE_KEYS[phase]) : "");
  return (
    <li data-request-phase={part.phase} className="space-y-1">
      <p className="flex flex-wrap justify-between gap-x-3">
        <span dir="auto">{part.label}</span>
        <span
          dir="auto"
          className={part.phase === "attention" ? "text-destructive" : "text-muted-foreground"}
        >
          {state}
        </span>
      </p>
      {part.phase === "working" && percent !== undefined ? (
        <Progress value={percent} aria-label={part.label} />
      ) : null}
    </li>
  );
}

/** The buttons for what the viewer may do with a request now. */
export function RequestRecordActions({
  record,
  controls,
  className,
}: {
  record: RequestSystemRecord;
  controls: Pick<RequestActionControls, "start" | "isPending" | "isBusy">;
  className?: string;
}) {
  const t = useT();
  const actions = record.actions ?? [];
  if (actions.length === 0) return null;
  return (
    <div className={cn("flex flex-wrap items-center gap-2", className)}>
      {actions.map((action) => {
        const target = { type: "record", record, action } as const;
        return (
          <Button
            key={action.id}
            type="button"
            size="sm"
            variant={
              action.style === "primary"
                ? "default"
                : action.style === "danger"
                  ? "destructive"
                  : "outline"
            }
            // Not `disabled`: a disabled button would drop the focus the
            // dialog gives back, and start() already ignores a second click.
            aria-disabled={controls.isBusy || undefined}
            aria-busy={controls.isPending(target) || undefined}
            aria-label={t("web.requests.system.actionFor", {
              action: action.label,
              title: record.title,
            })}
            onClick={() => controls.start(target)}
            className="h-auto min-h-8 whitespace-normal aria-disabled:opacity-60"
          >
            <span dir="auto" className="wrap-anywhere">
              {action.label}
            </span>
          </Button>
        );
      })}
    </div>
  );
}
