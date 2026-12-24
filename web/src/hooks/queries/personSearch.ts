/**
 * People search, kept apart from the rest of the people hooks because the
 * global search dialog loads with every page.
 */
import { type QueryClient, useQuery, useQueryClient } from "@tanstack/react-query";

import type { QueryDefinition } from "@/api/types";
import {
  getPeopleSearchCapabilities,
  searchPeople,
  type PersonSearchMediaScope,
} from "@/api/v2/people";

import { personKeys } from "./keys";

export function fetchPeopleSearchCapabilities(queryClient: QueryClient) {
  return queryClient.fetchQuery({
    queryKey: personKeys.searchCapabilities(),
    queryFn: ({ signal }) => getPeopleSearchCapabilities({ signal }),
    staleTime: 5 * 60 * 1000,
  });
}

/**
 * Which rule extensions the server accepts. False until the capability
 * answers, so rules an older server would refuse are not offered meanwhile.
 */
export function useQueryRuleCapabilities() {
  const { data } = useQuery({
    queryKey: personKeys.searchCapabilities(),
    queryFn: ({ signal }) => getPeopleSearchCapabilities({ signal }),
    staleTime: 5 * 60 * 1000,
  });
  return {
    extendedRules: data?.extended_query_rules === true,
    showTitleRules: data?.show_title_rules === true,
    keywordRules: data?.keyword_rules === true,
  };
}

export function usePersonSearch(
  query: string,
  limit = 20,
  enabled = true,
  mediaScope?: QueryDefinition["media_scope"],
) {
  const normalizedQuery = query.trim();
  const queryClient = useQueryClient();
  // The people search does not know the scope of books in either format.
  const scope: PersonSearchMediaScope | undefined =
    mediaScope === "book" ? "audiobook" : mediaScope;

  return useQuery({
    queryKey: personKeys.search(normalizedQuery, limit, scope),
    queryFn: async ({ signal }) => {
      const capabilities = await fetchPeopleSearchCapabilities(queryClient);
      // This capability also guarantees viewer access filtering for All.
      if (!capabilities.people_media_scope) return [];
      return searchPeople(normalizedQuery, limit, { signal, mediaScope: scope });
    },
    enabled: enabled && normalizedQuery.length > 0,
    staleTime: 5 * 60 * 1000,
  });
}
