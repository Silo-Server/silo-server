import { useEffect } from "react";
import { useInfiniteQuery, useQueryClient } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";

import { getPersonMissingTitles } from "@/api/v2/people";
import { V2ProblemError } from "@/api/v2/request";
import RequestResultsGrid, {
  RequestResultsGridSkeleton,
  RequestResultsLoadMore,
} from "@/components/RequestResultsGrid";
import { Button } from "@/components/ui/button";
import { requestKeys } from "@/hooks/queries/keys";
import { useSubmitMediaRequest } from "@/hooks/useSubmitMediaRequest";
import { useT } from "@/i18n";
import { flattenResultPages, pendingPageSize } from "@/lib/mediaRequests";

/**
 * A person's movies and series the library does not have, on Discover's grid
 * with their roles and a Request action. The page shows it only while the
 * viewer can use requests.
 */
export default function PersonMissingTitles({
  personId,
  tmdbId,
  mediaType,
  onUnavailable,
}: {
  personId: string;
  tmdbId: string;
  mediaType: "movie" | "series" | undefined;
  /** The server refused the list because requests were turned off, for everyone or for this viewer. */
  onUnavailable: () => void;
}) {
  const t = useT();
  const { submit, isSubmitting } = useSubmitMediaRequest();
  const queryClient = useQueryClient();
  const query = useInfiniteQuery({
    queryKey: requestKeys.personMissing(personId, tmdbId, mediaType),
    queryFn: ({ pageParam, signal }) =>
      getPersonMissingTitles(personId, mediaType, pageParam, { signal }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.next || undefined,
    staleTime: 5 * 60 * 1000,
  });

  const problem = query.error instanceof V2ProblemError ? query.error.problemType : undefined;
  // A refusal kept from an earlier visit says nothing until it is read again.
  const unavailable =
    !query.isFetching && (problem === "capability_disabled" || problem === "permission_denied");
  useEffect(() => {
    if (!unavailable) return;
    // Drop every list read while requests were on: the view opens afresh later.
    queryClient.removeQueries({ queryKey: requestKeys.personMissingAll() });
    void queryClient.invalidateQueries({ queryKey: requestKeys.personMissingCapability() });
    void queryClient.invalidateQueries({ queryKey: requestKeys.status() });
    onUnavailable();
  }, [unavailable, queryClient, onUnavailable]);

  if (query.isPending || unavailable) return <RequestResultsGridSkeleton />;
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
  const cursorRefused = query.isFetchNextPageError && problem === "invalid_cursor";
  return (
    <div className="space-y-4">
      <RequestResultsGrid
        results={results}
        pendingCount={isFetchingNextPage ? pendingPageSize(pages) : 0}
        cardProps={(item) => ({
          detail: item.roles.join(", "),
          onRequest: () => submit(item),
          isRequesting: isSubmitting(item),
        })}
      />
      <RequestResultsLoadMore
        // Loading more would cancel a refresh and keep the pages it replaces.
        hasNextPage={hasNextPage && (!query.isFetching || isFetchingNextPage)}
        isFetchingNextPage={isFetchingNextPage}
        isError={query.isFetchNextPageError}
        onLoadMore={() => void (cursorRefused ? query.refetch() : query.fetchNextPage())}
      />
    </div>
  );
}
