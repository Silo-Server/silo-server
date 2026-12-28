import type { AdminSession } from "@/api/types";
import { Badge } from "@/components/ui/badge";
import { useLivePlaybackPosition } from "@/hooks/admin/useLivePlaybackPosition";
import { useT } from "@/i18n";
import { sessionProfileLabel } from "@/lib/adminSessionProfile";
import { classifyActivityMethod, getSessionClientLabel } from "@/pages/adminActivityPresentation";

import { formatPlayMethod } from "../format";
import { DetailCard, ListRow, ProgressBar } from "../ui";
import { playRowTitle } from "./playRowTitle";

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
      {sessions.map((session) => (
        <WatchingNowRow key={session.session_id} session={session} />
      ))}
    </DetailCard>
  );
}

function WatchingNowRow({ session }: { session: AdminSession }) {
  const t = useT();
  const position = useLivePlaybackPosition(session);
  const duration = session.file_duration;
  const meta = [
    session.watch_party_guest
      ? sessionProfileLabel(t, session)
      : session.profile_name
        ? t("web.admin.users.detail.overview.watching.profile", { name: session.profile_name })
        : "",
    getSessionClientLabel(session),
    session.client_ip ?? "",
  ]
    .filter(Boolean)
    .join(" · ");
  return (
    <ListRow
      {...playRowTitle(t, session)}
      meta={
        <>
          {meta}
          {duration ? (
            <ProgressBar className="mt-1.5 max-w-52" value={position / duration} />
          ) : null}
        </>
      }
      trailing={
        duration
          ? t("web.admin.users.detail.overview.watching.position", {
              position: minutes(position),
              duration: Math.round(duration / 60),
            })
          : undefined
      }
    />
  );
}
