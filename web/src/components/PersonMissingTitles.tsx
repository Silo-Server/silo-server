import { useEffect, useRef } from "react";
import { useQuery } from "@tanstack/react-query";
import { CircleCheck, RefreshCw } from "lucide-react";

import { getPersonMissingTitles } from "@/api/v2/people";
import RequestPosterCard from "@/components/RequestPosterCard";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { requestKeys } from "@/hooks/queries/keys";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useSubmitMediaRequest } from "@/hooks/useSubmitMediaRequest";
import { useUICustomization } from "@/hooks/useUICustomization";
import { useWatchlistTitleToggle } from "@/hooks/useWatchlistTitleToggle";
import { useT } from "@/i18n";
import { cardGridClasses } from "@/lib/uiCustomization";

/**
 * A person's movies and series the library does not have, as Discover cards
 * with the person's roles and a hover Request action. The list stays when
 * requests are off; only the action goes, and one note says why.
 */
export default function PersonMissingTitles({
  personId,
  mediaType,
}: {
  personId: string;
  mediaType: "movie" | "series" | undefined;
}) {
  const t = useT();
  const { cardPresentation } = useUICustomization();
  const gridClasses = cardGridClasses(cardPresentation.poster_size);
  const { submit, isSubmitting } = useSubmitMediaRequest();
  const watchlist = useWatchlistTitleToggle();
  const featureStatus = useRequestFeatureStatus();
  const query = useQuery({
    queryKey: requestKeys.personMissing(personId, mediaType),
    queryFn: ({ signal }) => getPersonMissingTitles(personId, mediaType, { signal }),
    staleTime: 5 * 60 * 1000,
    // A scan marks the list stale without reloading it; coming back to the
    // window picks that up.
    refetchOnWindowFocus: true,
  });
  // A list loaded while requests were off reads requests_disabled; once the
  // status says they are on, reload it (once per status answer, so a server
  // that still refuses cannot loop).
  const requestsOn = featureStatus.data?.requests_enabled === true;
  const listSaysOff =
    query.data?.items.some((item) => item.request.reason === "requests_disabled") ?? false;
  const reloadedFor = useRef<number | null>(null);
  const { refetch } = query;
  useEffect(() => {
    if (!requestsOn || !listSaysOff || reloadedFor.current === featureStatus.dataUpdatedAt) {
      return;
    }
    reloadedFor.current = featureStatus.dataUpdatedAt;
    void refetch();
  }, [requestsOn, listSaysOff, featureStatus.dataUpdatedAt, refetch]);

  if (query.isLoading) {
    return (
      <div className={gridClasses} aria-hidden>
        {Array.from({ length: 12 }).map((_, index) => (
          <Skeleton key={index} className="aspect-[2/3] w-full rounded-xl" />
        ))}
      </div>
    );
  }

  if (query.isError || !query.data) {
    return (
      <div
        className="search-paint-surface flex flex-col items-center justify-center gap-3 rounded-2xl border px-4 py-16 text-center"
        role="alert"
      >
        <p className="font-medium">{t("web.person.missingLoadFailed")}</p>
        <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
          <RefreshCw className="size-4" />
          {t("common.retry")}
        </Button>
      </div>
    );
  }

  const { items, tmdb_linked: linked } = query.data;
  if (!linked || items.length === 0) {
    return (
      <div className="flex flex-col items-center justify-center gap-3 rounded-2xl border border-dashed px-4 py-16 text-center">
        {linked ? (
          <CircleCheck className="text-muted-foreground size-8" strokeWidth={1.5} aria-hidden />
        ) : null}
        <p className="text-muted-foreground max-w-md text-sm">
          {linked ? t("web.person.missingEmpty") : t("web.person.missingUnlinked")}
        </p>
      </div>
    );
  }

  // A title requested before requests were turned off reads
  // already_requested, and a list cached before then still reads requestable,
  // so the feature status decides as well. Until it loads, cards stay inert.
  const requestsOff =
    featureStatus.data?.requests_enabled === false ||
    items.some((item) => item.request.reason === "requests_disabled");
  const canRequest = featureStatus.data?.requests_enabled === true && !requestsOff;

  return (
    <div className="space-y-4">
      {requestsOff ? (
        <p className="text-muted-foreground text-sm">{t("web.person.missingRequestsOff")}</p>
      ) : null}
      <div className={gridClasses}>
        {items.map((item) => (
          <RequestPosterCard
            key={`${item.media_type}-${item.tmdb_id}`}
            variant="discover"
            item={item}
            detail={item.roles.join(", ")}
            linked={canRequest}
            onRequest={canRequest ? () => submit(item) : undefined}
            isRequesting={isSubmitting(item)}
            onToggleWatchlist={watchlist.enabled ? () => watchlist.toggle(item) : undefined}
            isWatchlistPending={watchlist.isPending(item)}
            fluid
          />
        ))}
      </div>
    </div>
  );
}
