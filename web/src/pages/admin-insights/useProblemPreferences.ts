import { useCallback, useEffect, useMemo, useState } from "react";
import { useSearchParams } from "react-router";
import { useOptionalAuth } from "@/hooks/useAuth";

const FILTERS = [
  "range",
  "from",
  "to",
  "tz",
  "library_id",
  "user_id",
  "group_by",
  "client_name",
  "device_platform",
  "device_model",
  "play_method",
  "adaptation_reason",
  "problem_kind",
  "refusal_kind",
];

function filtersOnly(params: URLSearchParams) {
  const filters = new URLSearchParams();
  for (const key of FILTERS) {
    const value = params.get(key);
    if (value) filters.set(key, value);
  }
  return filters.toString();
}

export const PROBLEM_PAGE_SIZES = [10, 25, 50, 100];
const DEFAULTS = { filters: "", groups: 10, problems: 10, refusals: 10 };
type Preferences = typeof DEFAULTS;
export type ProblemTable = Exclude<keyof Preferences, "filters">;

function load(key: string | null): Preferences {
  if (!key) return DEFAULTS;
  try {
    const value = localStorage.getItem(key);
    if (value) {
      const saved = JSON.parse(value);
      const size = (n: unknown) =>
        typeof n === "number" && PROBLEM_PAGE_SIZES.includes(n) ? n : 10;
      return {
        filters:
          typeof saved.filters === "string" ? filtersOnly(new URLSearchParams(saved.filters)) : "",
        groups: size(saved.groups),
        problems: size(saved.problems),
        refusals: size(saved.refusals),
      };
    }
  } catch {
    // A browser can block local storage or contain an unreadable record.
  }
  return DEFAULTS;
}

function isDefault(p: Preferences) {
  return !p.filters && p.groups === 10 && p.problems === 10 && p.refusals === 10;
}

export function useProblemPreferences() {
  const id = useOptionalAuth()?.user?.id;
  const key = id ? `silo.admin.insights.problems.v1.u${id}` : null;
  const [raw, setParams] = useSearchParams();
  const [stored, setStored] = useState(() => ({ key, value: load(key) }));
  if (stored.key !== key) setStored({ key, value: load(key) });
  const prefs = stored.value;

  const save = useCallback(
    (value: Preferences) => {
      setStored({ key, value });
      if (!key) return;
      try {
        if (isDefault(value)) localStorage.removeItem(key);
        else localStorage.setItem(key, JSON.stringify(value));
      } catch {
        // Keep in-memory choices if storage is unavailable.
      }
    },
    [key],
  );

  // A link with filters describes a complete view. Merely opening it
  // shouldn't change what a clean visit will restore.
  const params = useMemo(() => {
    if (raw.get("tab") !== "problems" || raw.size !== 1 || !prefs.filters) return raw;
    return new URLSearchParams("tab=problems&" + prefs.filters);
  }, [raw, prefs.filters]);
  useEffect(() => {
    if (params !== raw) setParams(params, { replace: true });
  }, [params, raw, setParams]);

  const updateParams = useCallback(
    (mutate: (next: URLSearchParams) => void) => {
      const next = new URLSearchParams(params);
      mutate(next);
      if (params.get("tab") === "problems" && next.get("tab") === "problems") {
        save({ ...prefs, filters: filtersOnly(next) });
      }
      setParams(next, { replace: true });
    },
    [params, prefs, save, setParams],
  );

  const reset = useCallback(
    (next: URLSearchParams) => {
      if (next.get("tab") === "problems") save(DEFAULTS);
      setParams(next, { replace: true });
    },
    [save, setParams],
  );
  const setSize = (table: ProblemTable, size: number) => save({ ...prefs, [table]: size });
  return {
    params,
    updateParams,
    reset,
    sizes: prefs,
    setSize,
    hasPreferences: !isDefault(prefs) || !!filtersOnly(params),
  };
}
