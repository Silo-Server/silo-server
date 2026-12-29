import { useState, type ReactNode } from "react";

import { canReportIssues } from "@/api/v2/issues";
import { ReportProblemDialog } from "@/components/issues/ReportProblemDialog";
import { useIssueStatus } from "@/hooks/queries/issues";
import { PlayerIssueReportContext } from "@/player/context/PlayerIssueReportContext";
import type { PlayerProblemReportContext, SeriesContext } from "@/player/types";

/**
 * "Report an issue" from the player: while the viewer can report the movie or
 * episode playing, the player inside offers it, and the report form opens with
 * the playback context the player hands over.
 */
export function WatchIssueReport({
  kind,
  contentId,
  title,
  seriesContext,
  children,
}: {
  kind?: "movie" | "episode";
  contentId: string;
  title: string;
  seriesContext?: SeriesContext;
  children: ReactNode;
}) {
  const issueStatus = useIssueStatus({ enabled: kind !== undefined });
  const canReport = kind !== undefined && canReportIssues(issueStatus.data);
  const [report, setReport] = useState<PlayerProblemReportContext | null>(null);
  return (
    <PlayerIssueReportContext.Provider value={canReport ? setReport : undefined}>
      {children}
      {canReport && kind ? (
        <ReportProblemDialog
          open={report !== null}
          onOpenChange={(open) => {
            if (!open) setReport(null);
          }}
          target={{ kind, contentId }}
          subject={{
            kind,
            content_id: contentId,
            title: seriesContext?.seriesTitle || title,
            ...(seriesContext?.seriesTitle
              ? {
                  season_number: seriesContext.currentSeason,
                  episode_number: seriesContext.currentEpisode,
                  episode_title: title,
                }
              : {}),
          }}
          categories={issueStatus.data?.categories ?? []}
          playback={
            report
              ? {
                  sessionId: report.sessionId,
                  positionMs: report.positionSeconds * 1000,
                  fileId: report.fileId != null ? String(report.fileId) : undefined,
                  observations: {
                    subtitle_delay_ms: report.subtitleDelayMs,
                    dropped_frames: report.droppedFrames,
                    decode_engine: report.decodeEngine,
                  },
                }
              : undefined
          }
        />
      ) : null}
    </PlayerIssueReportContext.Provider>
  );
}
