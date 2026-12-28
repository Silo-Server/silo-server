import { useEffect, useState, type ReactNode } from "react";
import { Link } from "react-router";

import { captureAdminTvAuthority, type Guarded } from "@/api/v2/adminTv";
import type { AdminAuthority } from "@/api/v2/adminAuthority";
import { isNotFoundProblem, readableErrorText } from "@/api/v2/request";
import PageUnavailable from "@/components/PageUnavailable";
import { Button } from "@/components/ui/button";
import { useT, type MessageKey } from "@/i18n";

/** The words for one kind of record: `all` links back to its list. */
export type LoadedRecordText = Record<
  "notFoundTitle" | "notFoundDescription" | "all" | "loadFailedTitle" | "loading",
  MessageKey
>;

/** Reads one record for its editor, and says so when it is gone or cannot be read. */
export function LoadedRecord<T>({
  read,
  listHref,
  text,
  children,
}: {
  read: (authority: AdminAuthority) => Promise<Guarded<T>>;
  listHref: string;
  text: LoadedRecordText;
  children: (loaded: Guarded<T>) => ReactNode;
}) {
  const t = useT();
  const [authority] = useState(captureAdminTvAuthority);
  const [loaded, setLoaded] = useState<Guarded<T> | null>(null);
  const [failure, setFailure] = useState<unknown>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let cancelled = false;
    read(authority).then(
      (editor) => {
        if (!cancelled) setLoaded(editor);
      },
      (err: unknown) => {
        if (!cancelled) setFailure(err);
      },
    );
    return () => {
      cancelled = true;
    };
    // `read` is made by the caller for one id; the page is keyed by that id.
    // eslint-disable-next-line react-hooks/exhaustive-deps -- `read` is a new function each render
  }, [authority, attempt]);

  if (loaded) return <>{children(loaded)}</>;
  if (failure && isNotFoundProblem(failure))
    return (
      <PageUnavailable title={t(text.notFoundTitle)} description={t(text.notFoundDescription)}>
        <Button asChild variant="outline">
          <Link to={listHref}>{t(text.all)}</Link>
        </Button>
      </PageUnavailable>
    );
  if (failure)
    return (
      <PageUnavailable
        title={t(text.loadFailedTitle)}
        description={readableErrorText(failure, t("web.admin.tv.common.actionFailed"))}
        onRetry={() => {
          setFailure(null);
          setAttempt((count) => count + 1);
        }}
      />
    );
  return <p role="status">{t(text.loading)}</p>;
}
