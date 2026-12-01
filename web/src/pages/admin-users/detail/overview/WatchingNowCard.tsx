import type { AdminSession } from "@/api/types";
import { Badge } from "@/components/ui/badge";
import { useT } from "@/i18n";
import { classifyActivityMethod } from "@/pages/adminActivityPresentation";

import { episodeCode, formatPlayMethod } from "../format";
import { DetailCard, ListRow, ProgressBar } from "../ui";

/** The session's title from metadata; empty when it has none. */
function sessionTitle(session: AdminSession): string {
  if (session.series_title) {
    const code = episodeCode(session.season_number, session.episode_number);
    return code ? `${session.series_title} · ${code}` : session.series_title;
  }
  return session.media_title ?? "";
}

function minutes(seconds: number | null | undefined) {
  return Math.max(0, Math.floor((seconds ?? 0) / 60));
}

/** What the account is playing right now; shown only while it plays something. */
export function WatchingNowCard({ sessions }: { sessions: AdminSession[] }) {
  const t = useT();
  const first = sessions[0];
  return (
    <DetailCard
      title={
        <span className="inline-flex items-center gap-2">
          <span aria-hidden="true" className="bg-success size-2 rounded-full" />
          {t("web.admin.users.detail.common.watchingNow")}
        </span>
      }
      actions={
        first ? (
          <Badge variant="outline">{formatPlayMethod(classifyActivityMethod(first))}</Badge>
        ) : null
      }
    >
      {sessions.map((session) => {
        const duration = session.file_duration;
        const meta = [
          session.profile_name
            ? t("web.admin.users.detail.overview.watching.profile", { name: session.profile_name })
            : "",
          session.client_label || session.client_name || "",
          session.client_ip ?? "",
        ]
          .filter(Boolean)
          .join(" · ");
        const title = sessionTitle(session);
        return (
          <ListRow
            key={session.session_id}
            title={title || t("web.admin.users.detail.common.unknownTitle")}
            titleKind={title ? "metadata" : undefined}
            meta={
              <>
                {meta}
                {duration ? (
                  <ProgressBar
                    className="mt-1.5 max-w-52"
                    value={session.position_seconds / duration}
                  />
                ) : null}
              </>
            }
            trailing={
              duration
                ? t("web.admin.users.detail.overview.watching.position", {
                    position: minutes(session.position_seconds),
                    duration: Math.round(duration / 60),
                  })
                : undefined
            }
          />
        );
      })}
    </DetailCard>
  );
}
