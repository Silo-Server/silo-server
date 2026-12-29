import type { QueryClient } from "@tanstack/react-query";

/**
 * Reads the On Now rows again, the administrator's and every profile's, after
 * Home sections were deleted or replaced: the server moved the rows that
 * stood after them, so the rows held here, and the version a change is sent
 * over, are out of date. The keys are `tvKeys.homeRows` and the "homeRows"
 * key of `useOnNowAdminRows`, matched here so Home doesn't load the admin code.
 */
export function invalidateOnNowRows(queryClient: QueryClient) {
  return queryClient.invalidateQueries({
    predicate: ({ queryKey }) =>
      (queryKey[0] === "tv" || (queryKey[0] === "admin" && queryKey[1] === "tv")) &&
      queryKey.includes("homeRows"),
  });
}
