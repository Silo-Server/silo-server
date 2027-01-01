import { useEffect, useState, type ReactNode } from "react";

import { Input } from "@/components/ui/input";
import { tvSearchText } from "@/hooks/queries/admin/tv";
import { useAccessSourceGroups } from "@/hooks/queries/admin/tvPickers";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";

const SEARCH_DEBOUNCE_MS = 250;

/** Says that a playlist no longer has a group, if so, and offers another in its place. */
export function ReplaceMissingGroup({
  sourceId,
  sourceName,
  group,
  children,
  disabled,
  onReplace,
  onRemove,
}: {
  sourceId: string;
  sourceName?: string;
  group: string;
  /** What that means, under the sentence. */
  children?: ReactNode;
  disabled?: boolean;
  onReplace: (group: string, channels: number) => void;
  onRemove: () => void;
}) {
  const t = useT();
  const [search, setSearch] = useState("");
  const wanted = useDebounce(search.trim(), SEARCH_DEBOUNCE_MS);
  // It may have channels that are only switched off. Looks until it is found or
  // there are no more: other groups can have its name in theirs.
  const same = useAccessSourceGroups(sourceId, tvSearchText(group), true);
  const exists = same.data?.pages.some((page) => page.items.some((item) => item.name === group));
  const { hasNextPage, isFetching, isError, fetchNextPage } = same;
  useEffect(() => {
    if (!exists && hasNextPage && !isFetching && !isError) void fetchNextPage();
  }, [exists, hasNextPage, isFetching, isError, fetchNextPage]);
  const gone = same.isSuccess && !exists && !hasNextPage;
  const groups = useAccessSourceGroups(sourceId, wanted, gone);
  const items = (groups.data?.pages.flatMap((page) => page.items) ?? []).filter(
    (item) => item.name,
  );
  if (!gone) return null;
  return (
    <div role="alert" className="border-destructive/40 space-y-2 rounded-lg border p-3 text-sm">
      <p className="wrap-anywhere">
        {t("web.admin.tv.liveAccess.editor.groupGone", {
          group,
          source: sourceName || t("web.admin.tv.liveAccess.names.gone"),
        })}
      </p>
      {children}
      {search || groups.hasNextPage ? (
        <Input
          type="search"
          value={search}
          onChange={(event) => setSearch(event.target.value)}
          placeholder={t("web.admin.tv.liveAccess.editor.findGroup")}
          aria-label={t("web.admin.tv.liveAccess.editor.findGroup")}
        />
      ) : null}
      <select
        className="border-input bg-background h-9 w-full rounded-md border px-2"
        aria-label={t("web.admin.tv.liveAccess.editor.replaceGroup", { group })}
        value=""
        disabled={disabled}
        onChange={(event) => {
          const picked = event.target.value;
          if (picked === "remove") onRemove();
          const item = items.find(({ name }) => picked === `group:${name}`);
          if (item) onReplace(item.name, item.channel_count);
        }}
      >
        <option value="">{t("web.admin.tv.liveAccess.editor.chooseGroup")}</option>
        {items.map((item) => (
          <option key={item.name} value={`group:${item.name}`}>
            {item.name}
          </option>
        ))}
        <option value="remove">{t("web.admin.tv.liveAccess.editor.removeGroup")}</option>
      </select>
    </div>
  );
}
