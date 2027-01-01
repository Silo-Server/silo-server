import type { ReactNode } from "react";
import { RefreshCw } from "lucide-react";
import type { MediaRequest } from "@/api/types";
import { RecordsLoading, RequestRecordList } from "@/components/requests/RequestRecordList";
import { Button } from "@/components/ui/button";
import { useMyMediaRequests } from "@/hooks/queries/useRequests";
import { useT } from "@/i18n";

/**
 * The household's requests while a plugin runs them, with the ones the
 * built-in system has from before under them.
 */
export function PluginRequests({
  intro,
  linkTitles,
  empty,
  renderBuiltIn,
}: {
  intro: string;
  linkTitles: boolean;
  empty: ReactNode;
  /** Draws the built-in system's requests, with its own actions. */
  renderBuiltIn: (requests: MediaRequest[]) => ReactNode;
}) {
  const t = useT();
  const earlier = useMyMediaRequests({ system: "built_in", limit: 100 });
  const earlierRequests = earlier.data ?? [];
  return (
    <div className="space-y-8">
      <div className="space-y-6">
        <p className="text-muted-foreground text-sm">{intro}</p>
        <RequestRecordList
          view="mine"
          linkTitles={linkTitles}
          loadFailed={t("web.requests.hub.loadFailed")}
          // "Nothing requested" is only true once both lists are read.
          empty={earlier.isPending ? <RecordsLoading /> : earlier.data?.length === 0 ? empty : null}
        />
      </div>
      {earlier.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
          <p className="text-muted-foreground">{t("web.requests.system.earlierFailed")}</p>
          <Button variant="outline" size="sm" onClick={() => void earlier.refetch()}>
            <RefreshCw className="size-4" aria-hidden="true" />
            {t("common.retry")}
          </Button>
        </div>
      ) : null}
      {earlierRequests.length > 0 ? (
        <section aria-labelledby="requests-earlier" className="space-y-4">
          <div>
            <h2 id="requests-earlier" className="text-foreground text-lg font-semibold">
              {t("web.requests.system.earlier")}
            </h2>
            <p className="text-muted-foreground text-sm">{t("web.requests.system.earlierIntro")}</p>
          </div>
          {renderBuiltIn(earlierRequests)}
        </section>
      ) : null}
    </div>
  );
}
