import { useState } from "react";
import {
  AlertCircle,
  Film,
  Image as ImageIcon,
  Layers,
  Subtitles,
  Tv,
  Volume2,
  type LucideIcon,
} from "lucide-react";

import type { AdminIssueTracker } from "@/api/v2/adminIssues";
import { knownIssueCategory, type IssueCategory, type IssueTargetKind } from "@/api/v2/issues";
import { PathText } from "@/components/PathText";
import { Badge } from "@/components/ui/badge";
import { useT } from "@/i18n";
import { issueCategoryLabel } from "@/lib/issueText";
import { cn } from "@/lib/utils";
import { TRACKER_STATE_LABELS } from "./issueModel";

/** Where a problem stands in the outside tracker; nothing when it isn't mirrored. */
export function TrackerStateBadge({
  tracker,
  className,
}: {
  tracker: AdminIssueTracker;
  className?: string;
}) {
  const t = useT();
  if (tracker.state === "none") return null;
  const trouble = tracker.state === "failed" || tracker.state === "unsupported";
  return (
    <Badge
      variant={trouble ? "destructive" : "outline"}
      className={cn("text-[0.6875rem]", className)}
    >
      {t(TRACKER_STATE_LABELS[tracker.state])}
    </Badge>
  );
}

const CATEGORY_ICONS: Record<IssueCategory, LucideIcon> = {
  video: Film,
  audio: Volume2,
  subtitles: Subtitles,
  metadata: ImageIcon,
  version: Layers,
  other: AlertCircle,
};

/** Category pill with a subtle icon so types scan quickly in the queue and sheet. */
export function IssueCategoryBadge({
  category,
  className,
}: {
  category: string;
  className?: string;
}) {
  const Icon = CATEGORY_ICONS[knownIssueCategory(category)];
  return (
    <Badge variant="secondary" className={cn("gap-1 font-medium", className)}>
      <Icon className="size-3 shrink-0 opacity-75" aria-hidden="true" />
      <span>{issueCategoryLabel(category)}</span>
    </Badge>
  );
}

/** Poster thumbnail for an issue's movie or series, with a media-kind fallback tile. */
export function IssuePoster({
  posterUrl,
  kind,
  className,
}: {
  posterUrl?: string;
  kind: IssueTargetKind;
  className?: string;
}) {
  const [failedSrc, setFailedSrc] = useState<string | null>(null);
  const showImage = Boolean(posterUrl) && failedSrc !== posterUrl;
  const FallbackIcon = kind === "movie" ? Film : Tv;
  return (
    <div
      className={cn(
        "bg-muted text-muted-foreground ring-border/50 flex aspect-[2/3] shrink-0 items-center justify-center overflow-hidden rounded-md ring-1",
        className,
      )}
    >
      {showImage ? (
        <img
          src={posterUrl}
          alt=""
          loading="lazy"
          decoding="async"
          onError={() => setFailedSrc(posterUrl ?? null)}
          className="h-full w-full object-cover"
        />
      ) : (
        <FallbackIcon className="size-4 opacity-70" aria-hidden="true" />
      )}
    </div>
  );
}

/**
 * Full on-disk file path with the parent directory muted and the filename
 * emphasized, preserving LTR path reading order and per-segment bidi isolation.
 */
export function FilePathDisplay({ path, className }: { path: string; className?: string }) {
  const lastSlash = Math.max(path.lastIndexOf("/"), path.lastIndexOf("\\"));
  if (lastSlash < 0 || lastSlash === path.length - 1) {
    return (
      <code
        dir="ltr"
        className={cn(
          "align-with-page text-foreground min-w-0 flex-1 font-mono text-xs leading-relaxed font-medium break-all",
          className,
        )}
      >
        <PathText path={path} />
      </code>
    );
  }
  const dirPart = path.slice(0, lastSlash + 1);
  const filePart = path.slice(lastSlash + 1);
  return (
    <code
      dir="ltr"
      className={cn(
        "align-with-page min-w-0 flex-1 font-mono text-xs leading-relaxed break-all",
        className,
      )}
    >
      <span className="text-muted-foreground">
        <PathText path={dirPart} />
      </span>
      <span className="text-foreground font-medium">
        <PathText path={filePart} />
      </span>
    </code>
  );
}
