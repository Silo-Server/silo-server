import { useMemo, useState } from "react";
import { Link } from "react-router";

import type { UnlinkedEpisodeFile } from "@/api/types";
import {
  CardField,
  CardFields,
  CardPath,
  DiagnosticsCard,
  DiagnosticsCardList,
  DiagnosticsSearch,
  PaginationBar,
  TOUCH_CONTROL_CLASS,
} from "@/components/admin/libraries/DiagnosticsListParts";
import {
  useWideTableLayout,
  usePagination,
} from "@/components/admin/libraries/diagnosticsListState";
import { Button } from "@/components/ui/button";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  flattenUnlinkedEpisodeFiles,
  useUnlinkedEpisodeFiles,
} from "@/hooks/queries/admin/libraries";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";
import { buildItemHref } from "@/lib/mediaNavigation";
import { cn } from "@/lib/utils";

const MESSAGE_CLASS =
  "border-border/40 bg-background/40 rounded-xl border px-4 py-8 text-center text-sm";

/** Files that belong to a series but to no episode, so no season lists them. */
export function UnlinkedEpisodeFilesSection() {
  const t = useT();
  const showTable = useWideTableLayout();
  const [search, setSearch] = useState("");
  const debouncedSearch = useDebounce(search, 250);
  const {
    data,
    isError,
    isFetchNextPageError,
    hasNextPage,
    fetchNextPage,
    isFetching,
    isFetchingNextPage,
    refetch,
  } = useUnlinkedEpisodeFiles({ search: debouncedSearch });
  const files = useMemo(() => flattenUnlinkedEpisodeFiles(data), [data]);
  const loadFailed = isError && !isFetchNextPageError;
  const searching = debouncedSearch.trim() !== "";
  const pag = usePagination(files);

  const seriesLink = (file: UnlinkedEpisodeFile) => (
    <>
      <Link
        to={buildItemHref({ contentId: file.content_id, libraryId: Number(file.library_id) })}
        className="hover:text-primary underline-offset-2 hover:underline"
      >
        {file.title}
      </Link>
      {file.year ? (
        <span className="text-muted-foreground ms-1 text-xs">
          {t("web.admin.libraries.unmatched.year", { year: file.year })}
        </span>
      ) : null}
    </>
  );

  return (
    <section className="surface-panel space-y-3 rounded-2xl border-0 p-4 sm:p-5">
      <div className="space-y-0.5">
        <h2 className="text-sm font-semibold">
          {t("web.admin.libraries.unlinkedEpisodeFiles.title")}
        </h2>
        <p className="text-muted-foreground text-xs">
          {t("web.admin.libraries.unlinkedEpisodeFiles.description", {
            code: (chunks) => <code className="font-mono">{chunks}</code>,
          })}
        </p>
      </div>
      <DiagnosticsSearch
        className="mb-2"
        placeholder={t("web.admin.libraries.unlinkedEpisodeFiles.filterPlaceholder")}
        value={search}
        onValueChange={(value) => {
          setSearch(value);
          pag.setPage(0);
        }}
      />
      {loadFailed && (
        <div role="alert" className={cn(MESSAGE_CLASS, "text-destructive space-y-2")}>
          <p>{t("web.admin.libraries.unlinkedEpisodeFiles.loadFailed")}</p>
          <Button variant="outline" size="sm" disabled={isFetching} onClick={() => void refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      )}
      {files.length === 0 ? (
        isError ? null : data === undefined ? (
          <div className={cn(MESSAGE_CLASS, "text-muted-foreground")}>{t("common.loading")}</div>
        ) : (
          <div className={cn(MESSAGE_CLASS, "text-muted-foreground")}>
            {searching
              ? t("web.admin.libraries.unlinkedEpisodeFiles.noMatches")
              : t("web.admin.libraries.unlinkedEpisodeFiles.empty")}
          </div>
        )
      ) : showTable ? (
        <div className="border-border/40 bg-background/40 overflow-x-auto rounded-xl border">
          <Table aria-label={t("web.admin.libraries.unlinkedEpisodeFiles.title")}>
            <TableHeader>
              <TableRow className="hover:bg-transparent [&>th]:whitespace-normal">
                <TableHead>{t("web.admin.libraries.column.title")}</TableHead>
                <TableHead>{t("web.admin.libraries.column.library")}</TableHead>
                <TableHead>{t("web.admin.libraries.column.filePath")}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {pag.rows.map((file) => (
                <TableRow key={file.file_id}>
                  <TableCell className="font-medium whitespace-normal">
                    <span dir="auto" className="bidi-text block min-w-32 wrap-anywhere">
                      {seriesLink(file)}
                    </span>
                  </TableCell>
                  <TableCell className="text-sm whitespace-normal">
                    <span
                      dir="auto"
                      className="align-with-page block w-fit max-w-full min-w-20 wrap-anywhere"
                    >
                      {file.library_name}
                    </span>
                  </TableCell>
                  <TableCell className="whitespace-normal">
                    <CardPath path={file.file_path} className="select-all" />
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      ) : (
        <DiagnosticsCardList>
          {pag.rows.map((file) => (
            <DiagnosticsCard key={file.file_id}>
              <h3 dir="auto" className="bidi-text font-medium break-words">
                {seriesLink(file)}
              </h3>
              <CardPath path={file.file_path} className="select-all" />
              <CardFields>
                <CardField label={t("web.admin.libraries.column.library")}>
                  {file.library_name}
                </CardField>
              </CardFields>
            </DiagnosticsCard>
          ))}
        </DiagnosticsCardList>
      )}
      <PaginationBar {...pag} />
      {isFetchNextPageError ? (
        <p role="alert" className="text-destructive text-xs">
          {t("web.admin.libraries.unlinkedEpisodeFiles.loadFailed")}
        </p>
      ) : null}
      {hasNextPage ? (
        <div className="mt-2 flex flex-wrap items-center justify-between gap-3 text-xs">
          <span className="text-muted-foreground tabular-nums">
            {t("web.admin.libraries.unlinkedEpisodeFiles.showing", {
              count: files.length,
              count_text: files.length,
            })}
          </span>
          <Button
            variant="outline"
            size="sm"
            className={cn("h-7 text-xs", TOUCH_CONTROL_CLASS)}
            disabled={isFetching || loadFailed}
            onClick={() => {
              void fetchNextPage();
            }}
          >
            {isFetchingNextPage
              ? t("web.admin.libraries.loadingMore")
              : t("web.admin.libraries.loadMore")}
          </Button>
        </div>
      ) : null}
    </section>
  );
}
