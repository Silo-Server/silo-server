import { useMemo, useState } from "react";
import type { UseInfiniteQueryResult } from "@tanstack/react-query";

import { tvSearchText, useAdminTvCollections, useAdminTvSources } from "@/hooks/queries/admin/tv";
import { useAccessChannels, useAccessSourceGroups } from "@/hooks/queries/admin/tvAccess";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";

import { AccessPicker } from "./AccessPicker";
import { useLocalPage, type PickerOption, type PickerPage } from "./pickerPage";

/** How long typing waits before a search reads the server. */
const SEARCH_DEBOUNCE_MS = 250;

/** A page over a list the server reads a page at a time. */
function serverPage<T>(
  read: UseInfiniteQueryResult<{ pages: T[] }>,
  options: readonly PickerOption[],
  pending: boolean,
): PickerPage {
  return {
    options: pending ? [] : options,
    isLoading: pending || read.isLoading,
    isError: !pending && read.isError && !read.isFetchNextPageError,
    retry: () => void read.refetch(),
    hasMore: !pending && read.hasNextPage,
    isLoadingMore: read.isFetchingNextPage,
    isMoreError: !pending && read.isFetchNextPageError,
    loadMore: () => void read.fetchNextPage(),
  };
}

interface PickerProps {
  value: PickerOption | null;
  onChange: (option: PickerOption) => void;
  disabled?: boolean;
}

/** A picker over a list read whole, searched and paged in the browser. */
function LocalPicker({
  label,
  placeholder,
  options,
  read,
  ...picker
}: PickerProps & {
  label: string;
  placeholder: string;
  options: readonly PickerOption[];
  read: Parameters<typeof useLocalPage>[2];
  onOpenChange: (open: boolean) => void;
}) {
  const [search, setSearch] = useState("");
  return (
    <AccessPicker
      label={label}
      placeholder={placeholder}
      search={search}
      onSearchChange={setSearch}
      page={useLocalPage(options, search, read)}
      {...picker}
    />
  );
}

/** A live source. */
export function SourcePicker({ value, onChange, disabled }: PickerProps) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const read = useAdminTvSources({ enabled: open, everyMs: false });
  const options = useMemo(
    () => (read.data ?? []).map((s) => ({ id: s.id, label: s.name })),
    [read.data],
  );
  return (
    <LocalPicker
      label={t("web.admin.tv.access.card.source")}
      placeholder={t("web.admin.tv.access.card.pickSource")}
      options={options}
      read={read}
      onOpenChange={setOpen}
      value={value}
      onChange={onChange}
      disabled={disabled}
    />
  );
}

/** One group of a live source, searched on the server, fifty at a time. */
export function SourceGroupPicker({
  sourceId,
  value,
  onChange,
  disabled,
}: PickerProps & { sourceId: string }) {
  const t = useT();
  const [search, setSearch] = useState("");
  const [open, setOpen] = useState(false);
  const debounced = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  const read = useAccessSourceGroups(sourceId, debounced, open);
  const options = useMemo(
    () =>
      (read.data?.pages ?? [])
        .flatMap((page) => page.items)
        // The channels in no group are not a group an allowance can name.
        .filter((group) => group.name !== "")
        .map((group) => ({ id: group.name, label: group.name })),
    [read.data],
  );
  return (
    <AccessPicker
      label={t("web.admin.tv.access.card.group")}
      placeholder={t("web.admin.tv.access.card.pickGroup")}
      value={value}
      onChange={onChange}
      search={search}
      onSearchChange={(value) => setSearch(tvSearchText(value))}
      page={serverPage(read, options, debounced !== search.trim())}
      disabled={disabled}
      onOpenChange={setOpen}
    />
  );
}

/** A channel collection. */
export function CollectionPicker({ value, onChange, disabled }: PickerProps) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const read = useAdminTvCollections({ enabled: open });
  const options = useMemo(
    () => (read.data ?? []).map((c) => ({ id: c.id, label: c.name })),
    [read.data],
  );
  return (
    <LocalPicker
      label={t("web.admin.tv.access.card.collection")}
      placeholder={t("web.admin.tv.access.card.pickCollection")}
      options={options}
      read={read}
      onOpenChange={setOpen}
      value={value}
      onChange={onChange}
      disabled={disabled}
    />
  );
}

/** A channel, searched on the server by name or number, twenty at a time. */
export function ChannelPicker({ value, onChange, disabled }: PickerProps) {
  const t = useT();
  const [search, setSearch] = useState("");
  const [open, setOpen] = useState(false);
  const debounced = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  const read = useAccessChannels(debounced, open);
  const options = useMemo(
    () =>
      (read.data?.pages ?? [])
        .flatMap((page) => page.items)
        .map((c) => ({ id: c.id, label: c.name, detail: c.number || undefined })),
    [read.data],
  );
  return (
    <AccessPicker
      label={t("web.admin.tv.access.explain.pick")}
      placeholder={t("web.admin.tv.access.explain.anyChannel")}
      value={value}
      onChange={onChange}
      search={search}
      onSearchChange={(value) => setSearch(tvSearchText(value))}
      page={serverPage(read, options, debounced !== search.trim())}
      disabled={disabled}
      onOpenChange={setOpen}
    />
  );
}
