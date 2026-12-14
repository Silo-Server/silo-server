import { useId, useRef, useState } from "react";
import { CircleCheck } from "lucide-react";
import { Link } from "react-router";

import {
  ISSUE_DESCRIPTION_MAX,
  issueCreateRefusal,
  knownIssueCategory,
  type IssueCategory,
  type IssueClientObservations,
  type IssueFeatureStatus,
  type IssueReport,
  type IssueReportCreateBody,
  type IssueTarget,
  type IssueTargetKind,
} from "@/api/v2/issues";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Textarea } from "@/components/ui/textarea";
import { useCreateIssueReport, useIssueStatus } from "@/hooks/queries/issues";
import { loadErrorDescription } from "@/components/loadErrorDescription";
import { useT, type Translate } from "@/i18n";
import {
  formatIssuePosition,
  issueCategoryLabel,
  issueReportHref,
  issueTargetName,
} from "@/lib/issueText";
import { cn } from "@/lib/utils";
import { randomUUID } from "@/lib/uuid";

/** A version the viewer can name in a report. */
export interface ReportProblemVersion {
  fileId: string;
  label: string;
}

/** What the player knows about the playback a report comes from. */
export interface ReportProblemPlayback {
  sessionId: string;
  positionMs: number;
  fileId?: string;
  /** Facts only the client knows; empty ones are left out. */
  observations?: IssueClientObservations;
}

export interface ReportProblemTarget {
  kind: IssueTargetKind;
  contentId: string;
}

interface ReportProblemDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  target: ReportProblemTarget;
  /** What the dialog names as being reported, such as "1883 · S1E2 · Behind Us, a Cliff". */
  subject?: IssueTarget;
  /** The capability's categories, in display order. */
  categories: readonly string[];
  /** The title's versions; the picker shows when there are two or more. */
  versions?: readonly ReportProblemVersion[];
  /** The version the picker starts on; all versions when absent. */
  defaultFileId?: string;
  /** Set when reporting from the player: the playing file is the version. */
  playback?: ReportProblemPlayback;
}

const ALL_VERSIONS = "all";

/**
 * "Report an issue" for a movie, series, season or episode, from its page or
 * from the player. One component for both, so both send the same report.
 */
export function ReportProblemDialog({ open, onOpenChange, ...props }: ReportProblemDialogProps) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        {/* Mounted only while open, so each opening starts a new report. */}
        {open ? <ReportProblemForm {...props} onClose={() => onOpenChange(false)} /> : null}
      </DialogContent>
    </Dialog>
  );
}

function uniqueCategories(categories: readonly string[]): IssueCategory[] {
  const out: IssueCategory[] = [];
  for (const category of categories) {
    const known = knownIssueCategory(category);
    if (!out.includes(known)) out.push(known);
  }
  return out;
}

/**
 * Whether a report goes to the outside tracker, which may take only some
 * categories. Null while that still depends on the category being picked.
 */
function sentToTracker(status: IssueFeatureStatus, category: IssueCategory | null): boolean | null {
  if (!status.shared_with_tracker) return false;
  // No categories listed means the tracker takes every one.
  if (status.tracker_categories.length === 0) return true;
  return category === null ? null : status.tracker_categories.includes(category);
}

function observationsBody(observations: IssueClientObservations | undefined) {
  if (!observations) return {};
  const kept = Object.fromEntries(
    Object.entries(observations).filter(([, value]) => value !== undefined && value !== ""),
  ) as IssueClientObservations;
  return Object.keys(kept).length > 0 ? { client_observations: kept } : {};
}

function refusalText(t: Translate, error: unknown): string {
  switch (issueCreateRefusal(error)) {
    case "unavailable":
      return t("web.issues.report.error.unavailable");
    case "disabled":
      return t("web.issues.report.error.disabled");
    case "quota":
      return t("web.issues.report.error.quota");
    case "later":
      return t("web.issues.report.error.later");
    default:
      return error instanceof Error && error.message
        ? error.message
        : t("web.issues.report.error.generic");
  }
}

function ReportProblemForm({
  target,
  subject,
  categories,
  versions = [],
  defaultFileId,
  playback,
  onClose,
}: Omit<ReportProblemDialogProps, "open" | "onOpenChange"> & { onClose: () => void }) {
  const t = useT();
  const descriptionId = useId();
  const descriptionHintId = useId();
  const versionId = useId();
  const create = useCreateIssueReport();
  // Read fresh each time the form opens: what it says about the tracker must
  // match where the report goes, so it can't be sent until that read is in.
  const status = useIssueStatus({ refetchOnMount: "always" });
  const [category, setCategory] = useState<IssueCategory | null>(null);
  const [description, setDescription] = useState("");
  const [fileId, setFileId] = useState(() =>
    defaultFileId && versions.some((version) => version.fileId === defaultFileId)
      ? defaultFileId
      : ALL_VERSIONS,
  );
  const [created, setCreated] = useState<IssueReport | null>(null);
  // Whether this opening has had a fresh status read.
  const [readSinceOpen, setReadSinceOpen] = useState(false);
  // One submission keeps its id across retries, so a retry after a lost
  // answer finds the report the first try made. Changing the report starts
  // a new submission.
  const submission = useRef<{ id: string; fingerprint: string } | null>(null);

  const shownCategories = uniqueCategories(categories);
  const hasVersions = !playback && (target.kind === "movie" || target.kind === "episode");
  const showVersionPicker = hasVersions && versions.length > 1;
  const trimmed = description.trim();
  const needsDescription = category === "other" && trimmed === "";
  const subjectName = subject ? issueTargetName(subject) : null;
  const tooLong = description.length > ISSUE_DESCRIPTION_MAX;
  // Only a fresh, successful read says where the report goes; a cached one
  // left by a failed refresh, or by one waiting for the network, may be out
  // of date.
  const statusFresh = status.isSuccess && status.fetchStatus === "idle";
  if (statusFresh && !readSinceOpen) setReadSinceOpen(true);
  const canSubmit =
    category !== null && !needsDescription && !tooLong && !create.isPending && statusFresh;
  // What goes with the report, then who can read it. Who can read it waits for
  // a fresh read in this opening: until then the dialog can't know. After one,
  // a background refresh (on reconnect, or when the tab comes back) keeps that
  // read's sentence instead of blanking it and announcing it again; a refresh
  // that fails still takes it away. With a tracker that takes only some
  // categories, it also waits for a category, which a report can't go without.
  const included = t(
    playback ? "web.issues.report.playbackIncluded" : "web.issues.report.titleIncluded",
  );
  const toTracker = status.isSuccess && readSinceOpen ? sentToTracker(status.data, category) : null;
  const audience =
    toTracker === null
      ? null
      : t(toTracker ? "web.issues.report.descriptionTracker" : "web.issues.report.description");

  function submit() {
    if (!canSubmit || category === null) return;
    const body: Omit<IssueReportCreateBody, "submission_id"> = {
      target: { kind: target.kind, content_id: target.contentId },
      category,
      ...(trimmed ? { description: trimmed } : {}),
      ...(playback
        ? {
            playback_session_id: playback.sessionId,
            position_ms: Math.max(0, Math.round(playback.positionMs)),
            ...(playback.fileId ? { media_file_id: playback.fileId } : {}),
            ...observationsBody(playback.observations),
          }
        : showVersionPicker && fileId !== ALL_VERSIONS
          ? { media_file_id: fileId }
          : {}),
    };
    const fingerprint = JSON.stringify(body);
    if (submission.current?.fingerprint !== fingerprint) {
      submission.current = { id: randomUUID(), fingerprint };
    }
    create.mutate({ ...body, submission_id: submission.current.id }, { onSuccess: setCreated });
  }

  if (created) {
    return (
      <>
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <CircleCheck className="text-primary size-5" aria-hidden="true" />
            {t("web.issues.report.sent.title")}
          </DialogTitle>
          <DialogDescription>{t("web.issues.report.sent.description")}</DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button variant="outline" asChild>
            <Link to={issueReportHref(created.id)} onClick={onClose}>
              {t("web.issues.report.sent.view")}
            </Link>
          </Button>
          <Button onClick={onClose}>{t("common.done")}</Button>
        </DialogFooter>
      </>
    );
  }

  return (
    <form
      className="grid gap-4"
      onSubmit={(event) => {
        event.preventDefault();
        submit();
      }}
    >
      <DialogHeader>
        <DialogTitle>{t("web.issues.report.title")}</DialogTitle>
        {subjectName ? (
          <p className="bidi-text text-sm font-medium break-words" dir="auto">
            {playback
              ? t("web.issues.report.subjectAtPosition", {
                  subject: subjectName,
                  position: formatIssuePosition(playback.positionMs),
                })
              : subjectName}
          </p>
        ) : null}
      </DialogHeader>

      <fieldset className="grid gap-2" disabled={create.isPending}>
        <legend className="mb-2 text-sm font-medium">{t("web.issues.report.categoryLabel")}</legend>
        <div className="flex flex-wrap gap-2">
          {shownCategories.map((value) => (
            <Button
              key={value}
              type="button"
              size="sm"
              variant={category === value ? "default" : "outline"}
              aria-pressed={category === value}
              // No colour transition: a busy page (the player) can stall it
              // halfway, leaving the chosen chip grey on grey.
              className="rounded-full transition-none"
              onClick={() => setCategory(value)}
            >
              {issueCategoryLabel(value)}
            </Button>
          ))}
        </div>
      </fieldset>

      {showVersionPicker ? (
        <div className="grid gap-2">
          <Label htmlFor={versionId}>{t("web.issues.report.versionLabel")}</Label>
          <Select value={fileId} onValueChange={setFileId} disabled={create.isPending}>
            <SelectTrigger id={versionId} className="w-full">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL_VERSIONS}>{t("web.issues.version.all")}</SelectItem>
              {versions.map((version) => (
                <SelectItem key={version.fileId} value={version.fileId}>
                  {version.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      ) : null}

      <div className="grid gap-2">
        <Label htmlFor={descriptionId}>
          {category === "other"
            ? t("web.issues.report.noteLabelRequired")
            : t("web.issues.report.noteLabel")}
        </Label>
        <Textarea
          id={descriptionId}
          value={description}
          disabled={create.isPending}
          aria-invalid={tooLong || undefined}
          aria-describedby={needsDescription ? descriptionHintId : undefined}
          placeholder={t("web.issues.report.notePlaceholder")}
          className="min-h-24"
          onChange={(event) => setDescription(event.target.value)}
        />
        {tooLong ? (
          <p className="text-destructive text-xs">
            {t("web.issues.report.noteTooLong", { max: ISSUE_DESCRIPTION_MAX })}
          </p>
        ) : needsDescription ? (
          <p id={descriptionHintId} className="text-muted-foreground text-xs">
            {t("web.issues.report.noteRequiredHint")}
          </p>
        ) : null}
      </div>

      {/* The live region is there from the start, so the sentence about who can
          read the report is announced when the read lands. */}
      <DialogDescription className="text-xs">
        {included} <span aria-live="polite">{audience}</span>
      </DialogDescription>

      {create.isError ? (
        <p role="alert" className={cn("text-destructive text-sm")}>
          {refusalText(t, create.error)}
        </p>
      ) : null}

      {status.isError && !status.isFetching ? (
        <div role="alert" className="flex flex-wrap items-center gap-2">
          <p className="text-destructive text-sm">{loadErrorDescription(status.error)}</p>
          <Button type="button" variant="outline" size="sm" onClick={() => void status.refetch()}>
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : null}

      <DialogFooter>
        <Button type="button" variant="ghost" onClick={onClose}>
          {t("common.cancel")}
        </Button>
        <Button type="submit" disabled={!canSubmit}>
          {create.isPending ? t("web.issues.report.sending") : t("web.issues.report.send")}
        </Button>
      </DialogFooter>
    </form>
  );
}
