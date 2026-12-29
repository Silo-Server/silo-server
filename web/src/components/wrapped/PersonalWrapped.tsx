import { useQuery } from "@tanstack/react-query";
import { v2 } from "@/api/v2/request";
import { historyKeys } from "@/hooks/queries/keys";
import { readAsProfile, type WrappedAccess } from "./wrappedAccess";
import WrappedStory, { type WrappedControls } from "./WrappedStory";

export default function PersonalWrapped({
  context,
  scope,
  ...controls
}: WrappedControls & WrappedAccess) {
  const { year, tz } = controls;
  const result = useQuery({
    queryKey: [...historyKeys.all, "wrapped", scope, year, tz],
    queryFn: ({ signal }) =>
      readAsProfile(context, (profileContext) =>
        v2("GET /api/v2/history/wrapped", { query: { year, tz }, profileContext, signal }),
      ),
    retry: false,
    // Keep the current story stable until the viewer closes it or changes year.
    staleTime: "static",
    gcTime: 0,
  });

  return (
    <WrappedStory
      {...controls}
      report={result.isSuccess ? { ...result.data, kind: "personal" } : undefined}
      error={result.isError}
      onRetry={() => void result.refetch()}
    />
  );
}
