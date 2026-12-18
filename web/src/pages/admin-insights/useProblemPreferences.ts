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

const DEFAULT_SIZE = 10;
export const PROBLEM_PAGE_SIZES = [DEFAULT_SIZE, 25, 50, 100];
const DEFAULTS = {
  filters: "",
  groups: DEFAULT_SIZE,
  problems: DEFAULT_SIZE,
  refusals: DEFAULT_SIZE,
};
type Preferences = typeof DEFAULTS;
type ProblemTable = Exclude<keyof Preferences, "filters">;

function load(key: string | null): Preferences {
  if (!key) return DEFAULTS;
  try {
    const value = localStorage.getItem(key);
    if (value) {
      const saved = JSON.parse(value);
      const size = (n: unknown) =>
        typeof n === "number" && PROBLEM_PAGE_SIZES.includes(n) ? n : DEFAULT_SIZE;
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
  return (
    !p.filters &&
    p.groups === DEFAULT_SIZE &&
    p.problems === DEFAULT_SIZE &&
    p.refusals === DEFAULT_SIZE
  );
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
    hasPreferences: !isDefault(prefs) || FILTERS.some((key) => !!params.get(key)),
  };
}
