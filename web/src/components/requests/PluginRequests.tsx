import type { ReactNode } from "react";
import { RefreshCw } from "lucide-react";
import type { MediaRequest } from "@/api/types";
import { RequestRecordList } from "@/components/requests/RequestRecordList";
import { Button } from "@/components/ui/button";
import { useBuiltInOpenRequests } from "@/hooks/queries/useRequestSystem";
import { useT } from "@/i18n";

/**
 * The household's requests while a plugin runs them, with the ones the
 * built-in system still has open under them.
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
  const earlier = useBuiltInOpenRequests(true);
  return (
    <div className="space-y-8">
      <div className="space-y-6">
        <p className="text-muted-foreground text-sm">{intro}</p>
        <RequestRecordList
          view="mine"
          linkTitles={linkTitles}
          loadFailed={t("web.requests.hub.loadFailed")}
          empty={earlier.requests.length > 0 ? null : empty}
        />
      </div>
      {earlier.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-3 text-sm">
          <p className="text-muted-foreground">{t("web.requests.system.earlierFailed")}</p>
          <Button variant="outline" size="sm" onClick={earlier.refetch}>
            <RefreshCw className="size-4" aria-hidden="true" />
            {t("common.retry")}
          </Button>
        </div>
      ) : null}
      {earlier.requests.length > 0 ? (
        <section aria-labelledby="requests-earlier" className="space-y-4">
          <div>
            <h2 id="requests-earlier" className="text-foreground text-lg font-semibold">
              {t("web.requests.system.earlier")}
            </h2>
            <p className="text-muted-foreground text-sm">{t("web.requests.system.earlierIntro")}</p>
          </div>
          {renderBuiltIn(earlier.requests)}
        </section>
      ) : null}
    </div>
  );
}
