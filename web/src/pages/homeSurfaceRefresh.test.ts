import { QueryClient, QueryObserver } from "@tanstack/react-query";
import { expect, it } from "vitest";
import { catalogKeys } from "@/hooks/queries/keys";
import { invalidateHomeRowCatalogQueries } from "./homeSurfaceRefresh";

it("discards an Explore all page still loading when the libraries change", async () => {
  const queryClient = new QueryClient();
  const queryKey = catalogKeys.list({
    source: "section",
    scope: "home",
    section_id: "recent",
    limit: 60,
    offset: 0,
  });
  const answers: ((titles: string) => void)[] = [];
  const unsubscribe = new QueryObserver(queryClient, {
    queryKey,
    queryFn: () => new Promise<string>((resolve) => answers.push(resolve)),
    staleTime: Number.POSITIVE_INFINITY,
  }).subscribe(() => {});

  const refreshed = invalidateHomeRowCatalogQueries(queryClient);
  await Promise.resolve();
  answers[0]?.("before the change");
  await expect.poll(() => answers.length).toBe(2);
  answers[1]?.("after the change");
  await refreshed;

  expect(queryClient.getQueryData(queryKey)).toBe("after the change");
  unsubscribe();
});
