import type { QueryGroup } from "@/api/types";

/** The server refuses narrator rules for ebooks. */
export function withoutNarratorRules(groups: QueryGroup[]): QueryGroup[] {
  return groups
    .map((group) => ({ ...group, rules: group.rules.filter((rule) => rule.field !== "narrator") }))
    .filter((group) => group.rules.length > 0);
}
