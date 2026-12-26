import { useQuery } from "@tanstack/react-query";
import { ArrowRight } from "lucide-react";
import { Fragment, useState, type FormEvent } from "react";
import { toast } from "sonner";

import { captureAdminTvAuthority } from "@/api/v2/adminTv";
import {
  isTvNumbersChanged,
  numberAdminTvChannels,
  undoAdminTvChannelNumbers,
  type AdminTvNumberChange,
  type AdminTvNumberPlace,
} from "@/api/v2/adminTvNumbers";
import { readableErrorText } from "@/api/v2/request";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { adminTvKeys, useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { counted } from "./live/liveText";
import { NO_NUMBER } from "./tvText";
import { useSingleFlight } from "./useGuardedEditor";

/** A channel others are put before or after. */
export interface NumberAnchor {
  id: string;
  name: string;
  number?: string | null;
}

/** Channels to be numbered. */
export interface NumberingRequest {
  /** In the order they are to have. */
  ids: string[];
  /** The channel's name, when it is one. */
  name?: string;
}

/** Where they go: at a number, beside a channel, or back where their source has them. */
export type NumberingPlace =
  | { number: number }
  | { side: "before" | "after"; anchor: NumberAnchor }
  | { source: true };

/** Of a longer run of alike changes, those shown at its start and at its end. */
const RUN = { start: 4, end: 2, whole: 8 };
/** How many of a run each press shows more. */
const MORE = 200;

/** A line of the preview: a change, or the channel others are put beside, which stays. */
type Line = AdminTvNumberChange | { stays: NumberAnchor };
const placed = (line: Line) => "placed" in line && line.placed;

/** The changes in the order of the new numbers, with the channel they go beside where it is. */
function linesOf(changes: readonly AdminTvNumberChange[], place: NumberingPlace): Line[] {
  if (!("anchor" in place) || changes.some((change) => change.channel_id === place.anchor.id))
    return [...changes];
  const first = Math.max(
    0,
    changes.findIndex((change) => change.placed),
  );
  // Those moved follow each other.
  const at =
    place.side === "after" ? first : first + changes.filter((change) => change.placed).length;
  return [...changes.slice(0, at), { stays: place.anchor }, ...changes.slice(at)];
}

function PreviewLine({ line }: { line: Line }) {
  const t = useT();
  if ("stays" in line)
    return (
      <li className="text-muted-foreground flex items-center gap-3 border-s-2 border-s-transparent px-3 py-1.5">
        <span dir="auto" className="min-w-0 flex-1 truncate">
          {line.stays.name}
        </span>
        <span className="shrink-0 tabular-nums">{line.stays.number ?? NO_NUMBER}</span>
      </li>
    );
  return (
    <li
      className={cn(
        "flex items-center gap-3 border-s-2 border-s-transparent px-3 py-1.5",
        line.placed && "border-s-primary bg-accent/60",
      )}
    >
      <span
        dir="auto"
        className={cn(
          "min-w-0 flex-1 truncate",
          line.placed ? "font-medium" : "text-muted-foreground",
        )}
      >
        {line.name}
      </span>
      {line.placed ? null : (
        <Badge variant="outline">{t("web.admin.tv.channels.arrange.madeRoom")}</Badge>
      )}
      <span className="flex shrink-0 items-center gap-1.5 tabular-nums">
        <span className="text-muted-foreground">{line.from || NO_NUMBER}</span>
        <ArrowRight className="text-muted-foreground size-3.5 rtl:rotate-180" aria-hidden="true" />
        <span>{line.to || NO_NUMBER}</span>
      </span>
    </li>
  );
}

/**
 * The lineup as it would be where it changes: what is moved, marked, between
 * the channels around it. A long run shows its start and its end, and the
 * rest when asked.
 */
function ChangeList({ lines }: { lines: readonly Line[] }) {
  const t = useT();
  const [opened, setOpened] = useState<ReadonlyMap<number, number>>(new Map());
  const runs: Line[][] = [];
  for (const line of lines) {
    const run = runs.at(-1);
    if (run && placed(run[0]!) === placed(line)) run.push(line);
    else runs.push([line]);
  }
  return (
    <ul
      aria-label={t("web.admin.tv.channels.arrange.preview")}
      // It scrolls, so the keyboard can be put on it.
      tabIndex={0}
      className="border-border divide-border/60 max-h-80 divide-y overflow-y-auto rounded-xl border text-sm"
    >
      {runs.map((run, index) => {
        const start = RUN.start + (opened.get(index) ?? 0);
        const left = run.length <= RUN.whole ? 0 : Math.max(0, run.length - start - RUN.end);
        const line = (item: Line) => (
          <PreviewLine key={"stays" in item ? item.stays.id : item.channel_id} line={item} />
        );
        if (left === 0) return <Fragment key={index}>{run.map(line)}</Fragment>;
        return (
          <Fragment key={index}>
            {run.slice(0, start).map(line)}
            <li className="px-1 py-0.5">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                onClick={() =>
                  setOpened(new Map(opened).set(index, (opened.get(index) ?? 0) + MORE))
                }
              >
                {t("web.admin.tv.channels.arrange.showMore", counted(left))}
              </Button>
            </li>
            {run.slice(-RUN.end).map(line)}
          </Fragment>
        );
      })}
    </ul>
  );
}

/**
 * What putting channels somewhere changes, before it is saved: every number,
 * those of the channels that make room too. What is saved is what was shown,
 * and the toast that says so undoes it.
 */
export function ChannelNumbersDialog({
  request,
  place,
  picking,
  onSide,
  onClose,
  onSaved,
}: {
  request: NumberingRequest;
  place: NumberingPlace;
  /** A place is being picked on the list, to go back to. */
  picking: boolean;
  /** Puts them on the other side of the channel they go beside. */
  onSide: (side: "before" | "after") => void;
  onClose: () => void;
  onSaved: () => void;
}) {
  const t = useT();
  const { ids } = request;
  const [authority] = useState(captureAdminTvAuthority);
  const invalidate = useInvalidateAdminTv();
  const [error, setError] = useState("");
  // The numbers changed under what was shown: said while there are new ones to save.
  const [changed, setChanged] = useState(false);
  const saving = useSingleFlight();
  const beside = "anchor" in place ? place : null;
  const to: AdminTvNumberPlace =
    "anchor" in place
      ? place.side === "before"
        ? { before: place.anchor.id }
        : { after: place.anchor.id }
      : place;

  const plan = useQuery({
    queryKey: [...adminTvKeys.all(), "numberPlan", ids, to] as const,
    queryFn: ({ signal }) => numberAdminTvChannels(ids, to, { profileContext: authority, signal }),
    retry: false,
    // What is shown is what is written: never from an earlier look.
    staleTime: 0,
    gcTime: 0,
  });
  const changes = plan.data?.changes ?? [];
  const others = changes.filter((change) => !change.placed).length;
  const unfollowing = changes.filter(
    (change) => change.followed_source && !change.follows_source,
  ).length;
  const ready = plan.data !== undefined && !plan.isFetching && !plan.isError;

  const undo = async (written: readonly AdminTvNumberChange[]) => {
    try {
      await undoAdminTvChannelNumbers(written, authority);
      toast.success(t("web.admin.tv.channels.arrange.undone"));
    } catch (err) {
      toast.error(
        isTvNumbersChanged(err)
          ? t("web.admin.tv.channels.arrange.undoChanged")
          : readableErrorText(err, t("web.admin.tv.common.actionFailed")),
      );
    } finally {
      void invalidate();
    }
  };

  function submit(event: FormEvent) {
    event.preventDefault();
    const shown = plan.data?.plan;
    if (!ready || !shown || changes.length === 0) return;
    void saving.run(async () => {
      setError("");
      setChanged(false);
      try {
        const { changes: written } = await numberAdminTvChannels(ids, to, {
          plan: shown,
          profileContext: authority,
        });
        onSaved();
        toast.success(t("web.admin.tv.channels.arrange.saved", counted(written.length)), {
          // Time to look at the list before it is gone.
          duration: 15_000,
          action: {
            label: t("web.admin.tv.channels.arrange.undo"),
            onClick: () => void undo(written),
          },
        });
        void invalidate();
      } catch (err) {
        if (isTvNumbersChanged(err)) {
          setChanged(true);
          await plan.refetch();
          return;
        }
        setError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      }
    });
  }

  return (
    <Dialog open onOpenChange={(open) => (open || saving.running.current ? undefined : onClose())}>
      <DialogContent className={cn("max-h-[calc(100dvh-2rem)] overflow-y-auto", TOUCH_TARGETS)}>
        <DialogHeader>
          <DialogTitle className="wrap-anywhere">
            {request.name
              ? t("web.admin.tv.channels.arrange.titleOne", { name: request.name })
              : t("web.admin.tv.channels.arrange.title", counted(ids.length))}
          </DialogTitle>
          <DialogDescription>{t("web.admin.tv.channels.arrange.description")}</DialogDescription>
        </DialogHeader>
        <form className="min-w-0 space-y-4" onSubmit={submit} noValidate>
          {beside ? (
            <div
              role="group"
              aria-label={t("web.admin.tv.channels.arrange.where")}
              className="border-border grid gap-0.5 rounded-lg border p-0.5 sm:grid-cols-2"
            >
              {(["before", "after"] as const).map((side) => (
                <Button
                  key={side}
                  type="button"
                  size="sm"
                  variant={beside.side === side ? "secondary" : "ghost"}
                  aria-pressed={beside.side === side}
                  disabled={saving.pending}
                  className="min-w-0"
                  onClick={() => {
                    setError("");
                    setChanged(false);
                    onSide(side);
                  }}
                >
                  <span className="truncate">
                    {t(
                      side === "before"
                        ? "web.admin.tv.channels.arrange.beforeOf"
                        : "web.admin.tv.channels.arrange.afterOf",
                      { name: beside.anchor.name },
                    )}
                  </span>
                </Button>
              ))}
            </div>
          ) : null}

          {plan.isError ? (
            <p role="alert" className="text-destructive text-sm">
              {readableErrorText(plan.error, t("web.admin.tv.common.actionFailed"))}
            </p>
          ) : !ready ? (
            <p role="status" className="text-muted-foreground text-sm">
              {t("web.admin.tv.channels.arrange.working")}
            </p>
          ) : changes.length === 0 ? (
            <p role="status" className="text-muted-foreground text-sm">
              {t("web.admin.tv.channels.arrange.nothing")}
            </p>
          ) : (
            <div className="space-y-2">
              <h3 className="text-sm font-medium">{t("web.admin.tv.channels.arrange.preview")}</h3>
              <ChangeList key={plan.data?.plan} lines={linesOf(changes, place)} />
              <div role="status" className="text-muted-foreground space-y-1 text-xs">
                {others > 0 ? (
                  <p>{t("web.admin.tv.channels.arrange.others", counted(others))}</p>
                ) : null}
                {unfollowing > 0 ? (
                  <p>{t("web.admin.tv.channels.arrange.unfollow", counted(unfollowing))}</p>
                ) : null}
              </div>
            </div>
          )}
          {error || (changed && ready && changes.length > 0) ? (
            <p role="alert" className="text-destructive text-sm">
              {error || t("web.admin.tv.channels.arrange.changed")}
            </p>
          ) : null}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={saving.pending} onClick={onClose}>
              {t(picking ? "web.admin.tv.channels.arrange.back" : "common.cancel")}
            </Button>
            <Button type="submit" disabled={saving.pending || !ready || changes.length === 0}>
              {saving.pending ? t("web.ui.saving") : t("web.admin.tv.channels.arrange.save")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
