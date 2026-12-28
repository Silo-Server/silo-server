import { useMemo, useState } from "react";

/** One choice of a picker: what it stands for, and how it reads. */
export interface PickerOption {
  id: string;
  label: string;
  /** A second line, such as a channel's number. */
  detail?: string;
}

/** What a picker shows for its search: the options read so far, and how to read more. */
export interface PickerPage {
  options: readonly PickerOption[];
  isLoading: boolean;
  /** The first read failed: nothing to show, and `retry` reads it again. */
  isError: boolean;
  retry: () => void;
  hasMore: boolean;
  isLoadingMore: boolean;
  /** Reading the next page failed: what was read stays, and `loadMore` tries again. */
  isMoreError: boolean;
  loadMore: () => void;
}

/** How many options a list read whole shows at a time. */
const LOCAL_PAGE = 50;

/**
 * A page over a list read whole (sources, collections): the options whose label holds the search, fifty at a time,
 * so a long list never mounts every row.
 */
export function useLocalPage(
  options: readonly PickerOption[] | undefined,
  search: string,
  read: { isLoading: boolean; isError: boolean; refetch: () => unknown },
): PickerPage {
  const [shown, setShown] = useState(LOCAL_PAGE);
  const needle = search.trim().toLocaleLowerCase();
  // A new search starts at the first page again.
  const [forSearch, setForSearch] = useState(needle);
  if (forSearch !== needle) {
    setForSearch(needle);
    setShown(LOCAL_PAGE);
  }
  const matching = useMemo(
    () =>
      (options ?? []).filter(
        (option) =>
          !needle ||
          option.label.toLocaleLowerCase().includes(needle) ||
          (option.detail ?? "").toLocaleLowerCase().includes(needle),
      ),
    [options, needle],
  );
  return {
    options: matching.slice(0, shown),
    isLoading: read.isLoading,
    isError: read.isError,
    retry: () => void read.refetch(),
    hasMore: matching.length > shown,
    isLoadingMore: false,
    isMoreError: false,
    loadMore: () => setShown((n) => n + LOCAL_PAGE),
  };
}
