import { useQuery } from "@tanstack/react-query";
import {
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { v2 } from "@/api/v2/request";
import { historyKeys } from "@/hooks/queries/keys";
import type { WrappedControls } from "./WrappedLauncher";
import WrappedStory from "./WrappedStory";

export default function PersonalWrapped({
  context,
  scope,
  ...controls
}: WrappedControls & {
  context: ProfileRequestContextSnapshot;
  scope: string;
}) {
  const { year, tz } = controls;
  const result = useQuery({
    queryKey: [...historyKeys.all, "wrapped", scope, year, tz],
    queryFn: async ({ signal }) => {
      if (!isCapturedProfileAuthorityActive(context)) throw new StaleApiRequestContextError();
      const report = await v2("GET /api/v2/history/wrapped", {
        query: { year, tz },
        profileContext: context,
        signal,
      });
      if (!isCapturedProfileAuthorityActive(context)) throw new StaleApiRequestContextError();
      return report;
    },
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
