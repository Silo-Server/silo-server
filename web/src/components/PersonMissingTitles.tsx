import { useInfiniteQuery } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";

import { getPersonMissingTitles } from "@/api/v2/people";
import { V2ProblemError } from "@/api/v2/request";
import RequestResultsGrid, {
  RequestResultsGridSkeleton,
  RequestResultsLoadMore,
} from "@/components/RequestResultsGrid";
import { Button } from "@/components/ui/button";
import { requestKeys } from "@/hooks/queries/keys";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useSubmitMediaRequest } from "@/hooks/useSubmitMediaRequest";
import { useT } from "@/i18n";
import { flattenResultPages, pendingPageSize } from "@/lib/mediaRequests";

/**
 * A person's movies and series the library does not have, on Discover's grid
 * with their roles and a Request action. While requests are off the titles
 * stay, without links or actions.
 */
export default function PersonMissingTitles({
  personId,
  tmdbId,
  mediaType,
}: {
  personId: string;
  tmdbId: string;
  mediaType: "movie" | "series" | undefined;
}) {
  const t = useT();
  const { submit, isSubmitting } = useSubmitMediaRequest();
  const status = useRequestFeatureStatus();
  const requestsOn = status.data?.requests_enabled === true;
  const query = useInfiniteQuery({
    queryKey: requestKeys.personMissing(personId, tmdbId, mediaType, requestsOn),
    queryFn: ({ pageParam, signal }) =>
      getPersonMissingTitles(personId, mediaType, pageParam, { signal }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next || undefined,
    enabled: !status.isPending,
    staleTime: 5 * 60 * 1000,
  });

  if (query.isPending) return <RequestResultsGridSkeleton />;
  const pages = query.data?.pages;
  if (!pages) {
    return (
      <div className="flex flex-col items-center gap-3 py-16 text-center" role="alert">
        <p className="font-medium">{t("web.person.missingLoadFailed")}</p>
        <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
          <RefreshCw className="size-4" />
          {t("common.retry")}
        </Button>
      </div>
    );
  }

  const results = flattenResultPages(pages);
  const { hasNextPage, isFetchingNextPage } = query;
  if (results.length === 0 && !hasNextPage) {
    return (
      <p className="text-muted-foreground py-16 text-center text-sm">
        {t(pages[0]?.linked ? "web.person.missingEmpty" : "web.person.missingUnlinked")}
      </p>
    );
  }
  // A cursor from before an access change is refused for good, so read the
  // list again from its first page.
  const cursorRefused =
    query.error instanceof V2ProblemError && query.error.problemType === "invalid_cursor";
  return (
    <div className="space-y-4">
      {requestsOn ? null : (
        <p className="text-muted-foreground text-sm">
          {t(
            status.data ? "web.person.missingRequestsOff" : "web.person.missingRequestStatusFailed",
          )}
        </p>
      )}
      <RequestResultsGrid
        results={results}
        pendingCount={isFetchingNextPage ? pendingPageSize(pages) : 0}
        cardProps={(item) => ({
          detail: item.roles.join(", "),
          linked: requestsOn,
          onRequest: requestsOn ? () => submit(item) : undefined,
          isRequesting: isSubmitting(item),
          // The server refuses these watchlist changes while requests are off.
          ...(requestsOn ? {} : { onToggleWatchlist: undefined }),
        })}
      />
      <RequestResultsLoadMore
        hasNextPage={hasNextPage}
        isFetchingNextPage={isFetchingNextPage}
        isError={query.isFetchNextPageError}
        onLoadMore={() => void (cursorRefused ? query.refetch() : query.fetchNextPage())}
      />
    </div>
  );
}
