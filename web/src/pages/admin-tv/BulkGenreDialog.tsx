import { useId, useMemo, useRef, useState } from "react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { toast } from "sonner";

import {
  adminTvScope,
  captureAdminTvAuthority,
  isTvLimitReached,
  type AdminTvWarning,
} from "@/api/v2/adminTv";
import { readableErrorText, v2 } from "@/api/v2/request";
import { StepDialog } from "@/components/calm/StepDialog";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  adminTvKeys,
  useAdminTvScheduledChannels,
  useInvalidateAdminTv,
} from "@/hooks/queries/admin/tv";
import { useDebounce } from "@/hooks/useDebounce";
import { useT, type MessageKey } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatCount } from "@/lib/numberFormat";
import { cn } from "@/lib/utils";

import {
  bulkCreateInBatches,
  bulkRows,
  defaultTicks,
  genreDraft,
  type BulkRow,
} from "./channelBulk";
import { randomSeed, type TvOrdering } from "./channelRule";
import { numberStartOf } from "./live/liveLogic";
import { counted } from "./live/liveText";
import { NO_NUMBER } from "./tvText";
import { useSingleFlight } from "./useGuardedEditor";

/** The orders a channel of one genre can have. */
const ORDERS: ReadonlyArray<[TvOrdering, MessageKey]> = [
  ["shuffle_shows", "web.admin.tv.builder.order.shuffleShows"],
  ["shuffle", "web.admin.tv.builder.order.shuffle"],
  ["oldest_first", "web.admin.tv.builder.order.oldestFirst"],
  ["newest_first", "web.admin.tv.builder.order.newestFirst"],
  ["added", "web.admin.tv.builder.order.added"],
];

/**
 * One channel per genre of the movies and shows in the libraries. The server
 * counts what each genre would play and says which numbers the channels would
 * get, without creating anything; the admin unticks the ones not wanted and
 * creates the rest. When only some of them could be made, the dialog stays,
 * shows which channels there are now, and can try the rest again.
 */
export function BulkGenreDialog({
  onClose,
  onCreated,
}: {
  onClose: () => void;
  onCreated: (warnings: AdminTvWarning[]) => void;
}) {
  const t = useT();
  const [authority] = useState(captureAdminTvAuthority);
  const [ordering, setOrdering] = useState<TvOrdering>("shuffle_shows");
  // Only explicit choices override the defaults if a refresh finds a new duplicate.
  const [picked, setPicked] = useState<ReadonlyMap<string, boolean>>(new Map());
  // The first number as typed; undefined while it is the server's.
  const [typedStart, setTypedStart] = useState<string>();
  const [error, setError] = useState("");
  const creation = useSingleFlight();
  const invalidate = useInvalidateAdminTv();
  // What the channels made here said, for the page once the dialog closes;
  // null while none was made.
  const said = useRef<AdminTvWarning[] | null>(null);
  const leave = () => (said.current ? onCreated([...new Set(said.current)]) : onClose());

  const filters = useQuery({
    queryKey: [...adminTvKeys.all(), "bulkGenres"],
    queryFn: async ({ signal }) =>
      (
        await v2("GET /api/v2/catalog/filters", {
          query: { type: "video", skip_technical: true },
          signal,
        })
      ).genres,
    staleTime: 60_000,
    retry: false,
  });
  const genres = filters.data;
  // The counts do not depend on the order, so one dry run serves the dialog.
  const dryRun = useQuery({
    // Not under the TV lists' key: the creation marks those stale, and must
    // not set off another count of every genre as the dialog closes.
    queryKey: ["admin", "tvBulkDryRun", adminTvScope(authority), genres],
    queryFn: ({ signal }) =>
      bulkCreateInBatches(
        genres!.map((genre) => genreDraft(genre, "shuffle", 0)),
        { dryRun: true, signal, profileContext: authority },
      ),
    enabled: genres !== undefined && genres.length > 0,
    staleTime: 30_000,
    gcTime: 0,
    retry: false,
  });
  // The channels as the list has them, to say which genres have one already.
  // Only scheduled channels are made from a genre, and a server holds at most 500 of them.
  const channels = useAdminTvScheduledChannels();
  const rows = useMemo(
    () => (channels.data ? bulkRows(genres ?? [], dryRun.data, channels.data) : []),
    [genres, dryRun.data, channels.data],
  );
  // A count of every genre is refused when the batch would pass the server's
  // channel limit. The genres can still be picked, without counts: a smaller
  // batch may well fit, and the creation says so if it does not.
  const noRoom = isTvLimitReached(dryRun.error);
  // A count says nothing about duplicates. Wait for the scheduled list,
  // including a refresh of a cached list, before offering any defaults.
  const failed = filters.isError || channels.isError || (dryRun.isError && !noRoom);
  const loading = filters.isLoading || channels.isFetching || dryRun.isLoading;
  const ready =
    !failed && !loading && channels.data !== undefined && (dryRun.data !== undefined || noRoom);
  const ticked = ready && dryRun.data ? defaultTicks(rows) : new Set<string>();
  for (const [genre, on] of picked) {
    if (on) ticked.add(genre);
    else ticked.delete(genre);
  }
  const chosen = rows.filter((row) => ticked.has(row.genre));
  // A first number typed here; left alone, the server's next free one.
  const start = typedStart?.trim();
  const badStart = !!start && numberStartOf(start) === null;
  const startNumber = start ? (numberStartOf(start) ?? undefined) : undefined;
  // The numbers are the server's to give: it passes over those in use. Asked
  // without rules, so nothing is counted for it.
  const asked = useDebounce(
    JSON.stringify([startNumber ?? null, chosen.map((row) => row.genre)]),
    200,
  );
  const numbered = useQuery({
    queryKey: ["admin", "tvBulkNumbers", adminTvScope(authority), asked],
    queryFn: async ({ signal }) => {
      const [from, names] = JSON.parse(asked) as [number | null, string[]];
      const items = await bulkCreateInBatches(
        names.map((name) => ({ name, auto_number: true })),
        { dryRun: true, startNumber: from ?? undefined, signal, profileContext: authority },
      );
      return new Map(names.map((name, index) => [name, items[index]?.number]));
    },
    enabled: ready && !badStart && !asked.endsWith("[]]"),
    placeholderData: keepPreviousData,
    gcTime: 0,
    retry: false,
  });
  const numbers = numbered.data ?? new Map<string, string | undefined>();
  const offered = chosen[0] && numbers.get(chosen[0].genre);

  const create = () =>
    creation.run(async () => {
      setError("");
      try {
        const made = await bulkCreateInBatches(
          chosen.map((row) => genreDraft(row.genre, ordering, randomSeed())),
          { dryRun: false, startNumber, profileContext: authority },
          (drafts, items) => {
            if (items)
              said.current = [...(said.current ?? []), ...items.flatMap((item) => item.warnings)];
            // Made, a genre is not to be made again if a later one is refused.
            // Where that is not known, only the list read again can say
            // whether it was: a tick set before that no longer counts.
            setPicked((now) => {
              const next = new Map(now);
              for (const { name } of drafts) {
                if (items) next.set(name, false);
                else next.delete(name);
              }
              return next;
            });
          },
        );
        toast.success(
          t("web.admin.tv.builder.bulk.created", {
            count: made.length,
            count_text: formatCount(made.length),
          }),
        );
        leave();
      } catch (err) {
        // The list says which of them have a channel now.
        void invalidate();
        setError(
          isTvLimitReached(err)
            ? t("web.admin.tv.channels.limitReached")
            : readableErrorText(err, t("web.admin.tv.common.actionFailed")),
        );
      }
    });

  return (
    <BulkGenrePicker
      onClose={() => {
        if (!creation.running.current) leave();
      }}
      description={t("web.admin.tv.builder.bulk.description")}
      numbering={{ typedStart, setTypedStart, offered, numbers, noRoom, badStart }}
      rows={rows}
      ordering={ordering}
      setOrdering={setOrdering}
      ticked={ticked}
      count={chosen.length}
      picked={picked}
      setPicked={setPicked}
      ready={ready}
      loading={loading}
      failed={failed}
      loadError={filters.error ?? channels.error ?? dryRun.error}
      onRetry={() => {
        if (filters.isError) void filters.refetch();
        if (channels.isError) void channels.refetch();
        if (dryRun.isError && !noRoom) void dryRun.refetch();
      }}
      error={error}
      blocked={badStart}
      pending={creation.pending}
      onCreate={() => void create()}
    />
  );
}

/** The genre review step. Server channels additionally reserve numbers. */
export function BulkGenrePicker({
  onClose,
  onBack,
  description,
  numbering,
  rows,
  ordering,
  setOrdering,
  ticked,
  count,
  picked,
  setPicked,
  ready,
  loading,
  failed,
  loadError,
  onRetry,
  error,
  blocked,
  pending,
  retryCreate = false,
  onCreate,
}: {
  onClose: () => void;
  onBack?: () => void;
  description: string;
  numbering?: {
    typedStart?: string;
    setTypedStart: (value: string | undefined) => void;
    offered?: string;
    numbers: ReadonlyMap<string, string | undefined>;
    noRoom: boolean;
    badStart: boolean;
  };
  rows: BulkRow[];
  ordering: TvOrdering;
  setOrdering: (order: TvOrdering) => void;
  ticked: ReadonlySet<string>;
  count: number;
  picked: ReadonlyMap<string, boolean>;
  setPicked: (next: ReadonlyMap<string, boolean>) => void;
  ready: boolean;
  loading: boolean;
  failed: boolean;
  loadError: unknown;
  onRetry: () => void;
  error: string;
  blocked: boolean;
  pending: boolean;
  retryCreate?: boolean;
  onCreate: () => void;
}) {
  const t = useT();
  const orderId = useId();
  const startId = useId();
  const title = useRef<HTMLHeadingElement>(null);
  const toggle = (genre: string, on: boolean) => setPicked(new Map(picked).set(genre, on));
  const toggleAll = (on: boolean) =>
    setPicked(new Map(rows.map((row) => [row.genre, on && (!!numbering || row.titles !== 0)])));

  return (
    <StepDialog
      size="picker"
      onClose={onClose}
      back={
        onBack && !pending && !retryCreate
          ? { label: t("common.back"), onClick: onBack }
          : undefined
      }
      onOpenFocus={() => title.current?.focus()}
      title={t("web.admin.tv.builder.bulk.title")}
      titleRef={title}
      description={description}
      notice={
        error ? (
          <p role="alert" className="text-destructive px-5 pb-3 text-sm sm:px-7">
            {error}
          </p>
        ) : null
      }
      footerStart={
        <span
          role="status"
          className="text-muted-foreground min-w-0 truncate text-[0.8125rem] max-sm:sr-only"
        >
          {ready
            ? t("web.admin.tv.builder.bulk.willCreate", {
                count,
                count_text: formatCount(count),
              })
            : ""}
        </span>
      }
      actions={
        <Button
          type="button"
          disabled={count === 0 || pending || !ready || blocked}
          onClick={onCreate}
        >
          {pending
            ? t("web.ui.saving")
            : retryCreate
              ? t("common.retry")
              : t("web.admin.tv.builder.bulk.create", {
                  count,
                  count_text: formatCount(count),
                })}
        </Button>
      }
    >
      <fieldset
        disabled={retryCreate || (pending && !numbering)}
        className="grid min-h-0 min-w-0 flex-1 grid-cols-1 content-start gap-4 overflow-y-auto px-5 pb-5 sm:px-7"
      >
        <div className="flex flex-wrap items-end gap-3">
          <div className="grid min-w-0 gap-1.5">
            <label htmlFor={orderId} className="text-sm leading-none font-medium">
              {t("web.admin.tv.builder.bulk.order")}
            </label>
            <Select value={ordering} onValueChange={(next) => setOrdering(next as TvOrdering)}>
              <SelectTrigger
                id={orderId}
                className="w-88 max-w-full text-start wrap-anywhere whitespace-normal data-[size=default]:h-auto data-[size=default]:min-h-9 *:data-[slot=select-value]:line-clamp-none"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {ORDERS.map(([value, name]) => (
                  <SelectItem key={value} value={value}>
                    {t(name)}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          {numbering ? (
            <div className="grid gap-1.5">
              <label htmlFor={startId} className="text-sm leading-none font-medium">
                {t("web.admin.tv.builder.bulk.firstNumber")}
              </label>
              <Input
                id={startId}
                inputMode="numeric"
                autoComplete="off"
                className="w-28"
                maxLength={9}
                value={numbering.typedStart ?? numbering.offered ?? ""}
                aria-invalid={numbering.badStart ? true : undefined}
                aria-describedby={`${startId}-help`}
                placeholder={numbering.offered}
                onChange={(event) => numbering.setTypedStart(event.target.value)}
                // Emptied, it is the server's number again.
                onBlur={() =>
                  numbering.typedStart?.trim() === ""
                    ? numbering.setTypedStart(undefined)
                    : undefined
                }
              />
            </div>
          ) : null}
          <div className="ms-auto flex gap-2">
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={!ready}
              onClick={() => toggleAll(true)}
            >
              {t("web.admin.tv.builder.bulk.selectAll")}
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={!ready}
              onClick={() => toggleAll(false)}
            >
              {t("web.admin.tv.builder.bulk.selectNone")}
            </Button>
          </div>
        </div>

        {numbering ? (
          <p
            id={`${startId}-help`}
            role={numbering.badStart ? "alert" : undefined}
            className={cn(
              "-mt-2 text-xs",
              numbering.badStart ? "text-destructive" : "text-muted-foreground",
            )}
          >
            {numbering.badStart
              ? t("web.admin.tv.live.field.numberStartInvalid")
              : t("web.admin.tv.builder.bulk.firstNumberHelp")}
          </p>
        ) : null}

        {failed ? (
          <div role="alert" className="space-y-2 text-sm">
            <p className="text-destructive">
              {readableErrorText(loadError, t("web.admin.tv.builder.bulk.failed"))}
            </p>
            <Button type="button" variant="outline" size="sm" onClick={onRetry}>
              {t("common.retry")}
            </Button>
          </div>
        ) : loading ? (
          <p role="status" className="text-muted-foreground py-6 text-sm">
            {t("web.admin.tv.builder.bulk.counting")}
          </p>
        ) : rows.length === 0 ? (
          <p className="text-muted-foreground py-6 text-sm">
            {t("web.admin.tv.builder.bulk.noGenres")}
          </p>
        ) : (
          <>
            {numbering?.noRoom ? (
              <p
                role="status"
                className="border-warning/40 bg-warning/10 rounded-xl border p-3 text-sm"
              >
                {t("web.admin.tv.builder.bulk.noRoom")}
              </p>
            ) : null}
            <div className="border-border overflow-x-auto rounded-xl border">
              <table className={cn("w-full text-sm", numbering && "min-w-[26rem]")}>
                <caption className="sr-only">{t("web.admin.tv.builder.bulk.tableCaption")}</caption>
                <thead className="text-muted-foreground text-start text-xs tracking-wider uppercase">
                  <tr className="border-border border-b">
                    <th scope="col" className="w-10 px-3 py-2.5">
                      <span className="sr-only">{t("web.admin.tv.builder.bulk.colCreate")}</span>
                    </th>
                    {numbering ? (
                      <th scope="col" className="w-16 px-2 py-2.5 text-start font-semibold">
                        {t("web.admin.tv.builder.bulk.colNumber")}
                      </th>
                    ) : null}
                    <th scope="col" className="px-2 py-2.5 text-start font-semibold">
                      {t("web.admin.tv.builder.bulk.colChannel")}
                    </th>
                    <th scope="col" className="px-3 py-2.5 text-start font-semibold">
                      {t("web.admin.tv.builder.bulk.colMatches")}
                    </th>
                  </tr>
                </thead>
                <tbody className="divide-border/60 divide-y">
                  {rows.map((row, index) => {
                    const on = ticked.has(row.genre);
                    // By place: a genre's name can hold spaces, which an id cannot.
                    const id = `${orderId}-row-${index}`;
                    return (
                      <tr key={row.genre} className={on ? undefined : "text-muted-foreground"}>
                        <td className="px-3 py-2.5">
                          <input
                            id={id}
                            type="checkbox"
                            className="accent-primary size-4"
                            checked={on}
                            aria-label={t("web.admin.tv.builder.bulk.tick", { name: row.genre })}
                            disabled={!numbering && row.titles === 0}
                            onChange={(event) => toggle(row.genre, event.target.checked)}
                          />
                        </td>
                        {numbering ? (
                          <td className="px-2 py-2.5 tabular-nums">
                            {numbering.numbers.get(row.genre) ?? NO_NUMBER}
                          </td>
                        ) : null}
                        <th scope="row" className="px-2 py-2.5 text-start font-medium">
                          <label htmlFor={id} dir="auto" className="cursor-pointer">
                            {row.genre}
                          </label>
                          {row.existing ? (
                            <span className="text-warning block text-xs font-normal">
                              {t("web.admin.tv.builder.bulk.existing", {
                                channel: row.existing.number
                                  ? `${row.existing.number} ${row.existing.name}`
                                  : row.existing.name,
                              })}
                            </span>
                          ) : null}
                        </th>
                        <td className="px-3 py-2.5 tabular-nums">
                          {row.titles === undefined
                            ? NO_NUMBER
                            : row.titles === 0
                              ? t("web.admin.tv.builder.bulk.nothing")
                              : joinList([
                                  ...(row.movies > 0
                                    ? [t("web.admin.tv.builder.bulk.movies", counted(row.movies))]
                                    : []),
                                  ...(row.series > 0
                                    ? [t("web.admin.tv.builder.bulk.shows", counted(row.series))]
                                    : []),
                                ])}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          </>
        )}
      </fieldset>
    </StepDialog>
  );
}
