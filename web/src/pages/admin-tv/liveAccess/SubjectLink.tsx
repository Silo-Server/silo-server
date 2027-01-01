import { Link } from "react-router";

import type { LiveAccessSubject } from "@/api/v2/adminTvLiveAccess";
import { useT } from "@/i18n";
import { TOUCH_HIT_AREA } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

const pageOf = (subject: LiveAccessSubject): string => {
  const user = `/admin/users/${encodeURIComponent(subject.user_id ?? "")}`;
  switch (subject.kind) {
    case "group":
      return `/admin/access-groups/${encodeURIComponent(subject.group_id ?? "")}`;
    case "user":
      return `${user}?tab=access`;
    case "profile":
      return `${user}?tab=profiles&profile=${encodeURIComponent(subject.profile_id ?? "")}`;
  }
};

/** A name that opens the page its access is set on. */
export function SubjectLink({
  subject,
  className,
}: {
  subject: LiveAccessSubject;
  className?: string;
}) {
  return (
    <Link
      to={pageOf(subject)}
      className={cn("underline underline-offset-2", TOUCH_HIT_AREA, className)}
    >
      <bdi>{subject.name}</bdi>
    </Link>
  );
}

/** “access group”, “user, own setting” or “profile of guest”. */
export function useSubjectKind() {
  const t = useT();
  return (subject: LiveAccessSubject): string =>
    subject.kind === "group"
      ? t("web.admin.tv.liveAccess.who.group")
      : subject.kind === "user"
        ? t("web.admin.tv.liveAccess.who.user")
        : t("web.admin.tv.liveAccess.who.profile", { user: subject.user_name ?? "" });
}
