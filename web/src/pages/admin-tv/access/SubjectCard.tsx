import { accessSubjectKey, type AccessSubjectRef } from "@/api/v2/adminTvAccess";
import { useT } from "@/i18n";

import { TvAllowancesCard } from "./TvAllowancesCard";

/**
 * The allowances card of one subject, with the words its kind takes. It is
 * keyed by its subject: a draft never outlives the subject it was made for.
 */
export function SubjectCard({
  subject,
  group,
  noLiveStreams = false,
  headingLevel,
  onDirtyChange,
}: {
  subject: AccessSubjectRef;
  /** The access group of an account. */
  group?: { id: string; name: string };
  /** No live streams are allowed here, so what is given here from a source stays hidden. */
  noLiveStreams?: boolean;
  headingLevel?: 2 | 3;
  onDirtyChange?: (dirty: boolean) => void;
}) {
  const t = useT();
  const label = t("web.tv.title");
  const card = (
    <TvAllowancesCard
      key={accessSubjectKey(subject)}
      subject={subject}
      group={group}
      headingLevel={headingLevel}
      onDirtyChange={onDirtyChange}
      description={t(`web.admin.tv.access.card.description.${subject.kind}`, { label })}
    />
  );
  // The card keeps its place whether or not the note shows, and so its draft.
  return (
    <div className="space-y-2">
      {noLiveStreams ? (
        <p role="note" className="text-muted-foreground text-sm">
          {t(
            subject.kind === "group"
              ? "web.admin.tv.access.card.noLiveStreamsGroup"
              : "web.admin.tv.access.card.noLiveStreams",
          )}
        </p>
      ) : null}
      {card}
    </div>
  );
}
