import {
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
} from "react";
import { useNavigate, useSearchParams } from "react-router";
import { ArrowLeft, ArrowRight, Check, Heart, Loader2, Sparkles, X } from "lucide-react";
import { toast } from "sonner";
import MediaCardArtwork, {
  MEDIA_CARD_TITLE_CLASS,
  MEDIA_CARD_META_CLASS,
} from "@/components/MediaCardArtwork";
import { Button } from "@/components/ui/button";
import RefreshFailedNotice from "@/components/RefreshFailedNotice";
import { numberText, useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type { SectionItem } from "@/api/types";
import { readableErrorText } from "@/api/v2/request";
import {
  TasteSeedSaveError,
  TASTE_SEED_PAGE_SIZE,
  tasteSeedItemsKey,
  useCheckTasteSeedFavorites,
  useTasteSeedItems,
  useSubmitTasteSeed,
} from "@/hooks/queries/tasteSeed";
import {
  MAX_ROUNDS,
  ROUND_SIZE,
  tasteBrowseBatch,
  tastePool,
  tasteRound,
  type TasteRound,
} from "./tasteSeedRound";

const MIN_PICKS = 3;

type PickEdit = { item: SectionItem; picked: boolean };

function subscribeToProfileChanges(notify: () => void) {
  window.addEventListener("storage", notify);
  return () => window.removeEventListener("storage", notify);
}

function activePickerKey() {
  return JSON.stringify(tasteSeedItemsKey(captureProfileRequestContext()));
}

export default function TasteSeed() {
  // A different profile may already have cached cards, so the query need
  // never become empty. Give each profile its own draft and pending reads.
  const scope = useSyncExternalStore(subscribeToProfileChanges, activePickerKey);
  return <TasteSeedDraft key={scope} profile={captureProfileRequestContext()} />;
}

function TasteSeedDraft({ profile }: { profile: ProfileRequestContextSnapshot | null }) {
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const t = useT();
  useDocumentTitle(t("web.home.tasteSeed.title"));

  const isReturning = searchParams.get("from") === "settings";
  // Finishing the picker opens the recommendations it just shaped; skipping
  // it, or returning from settings, goes back where the user came from.
  const exitPath = isReturning ? "/settings/personalize" : "/";
  const donePath = isReturning ? "/settings/personalize" : "/recommendations";

  const [userToggles, setUserToggles] = useState<Map<string, PickEdit>>(new Map());
  const [browseOrder, setBrowseOrder] = useState<string[]>([]);
  const [rounds, setRounds] = useState<TasteRound[]>([]);
  const [requestingRound, setRequestingRound] = useState(false);
  const round = rounds.at(-1);
  const heading = useRef<HTMLHeadingElement>(null);
  const readyToFocus = useRef(false);
  const submit = useSubmitTasteSeed(profile);
  const checkFavorites = useCheckTasteSeedFavorites(profile);
  const saveError = submit.error instanceof TasteSeedSaveError ? submit.error : null;
  const needsRefresh = !!saveError?.unconfirmed.length;
  const {
    data,
    error,
    refetch,
    fetchNextPage,
    hasNextPage,
    isFetching,
    isFetchingNextPage,
    isFetchNextPageError,
    isError,
    isPaused,
    isPending,
  } = useTasteSeedItems(profile, !submit.isPending && !needsRefresh);

  // An access reset clears the query. Drop the old picks and genre hints too.
  if (!data && (browseOrder.length || round || userToggles.size || requestingRound)) {
    setBrowseOrder([]);
    setRounds([]);
    setRequestingRound(false);
    setUserToggles(new Map());
  }
  useEffect(() => {
    if (!data && saveError) submit.reset();
  }, [data, saveError, submit]);

  // Retain the server order in the query cache. Only IDs the grid has
  // shown belong in its order, even if a round has read further ahead.
  const items = useMemo(() => {
    const items = new Map<string, SectionItem>();
    for (const page of data?.pages ?? []) {
      for (const item of page.items) items.set(item.content_id, item);
    }
    return items;
  }, [data]);
  const browsed = useMemo(() => {
    const visible = new Map<string, SectionItem>();
    for (const id of browseOrder) {
      const item = items.get(id);
      if (item) visible.set(id, item);
    }
    if (!visible.size) {
      const first = data?.pages.find((page) => page.items.length > 0);
      for (const item of first?.items.slice(0, TASTE_SEED_PAGE_SIZE) ?? []) {
        visible.set(item.content_id, item);
      }
    }
    return visible;
  }, [items, data, browseOrder]);

  // Explicit picks stay in click order, including picks from later rounds.
  const selected = useMemo(() => {
    const picks = new Map<string, SectionItem>();
    for (const [id, item] of browsed) {
      if (item.user_state?.is_favorite && !userToggles.has(id)) picks.set(id, item);
    }
    for (const [id, edit] of userToggles) {
      if (edit.picked) picks.set(id, items.get(id) ?? edit.item);
    }
    return picks;
  }, [items, browsed, userToggles]);

  const ready = selected.size >= MIN_PICKS;
  const shown = useMemo(() => new Set(rounds.flatMap((r) => r.ids)), [rounds]);
  const cards = round
    ? round.ids.flatMap((id) => items.get(id) ?? [])
    : Array.from(browsed.values());
  const available = (item: SectionItem) =>
    !selected.has(item.content_id) &&
    !userToggles.has(item.content_id) &&
    !shown.has(item.content_id) &&
    !item.user_state?.is_favorite &&
    !item.user_state?.not_interested;
  // A small library can run out before the last planned step.
  const totalRounds = hasNextPage
    ? MAX_ROUNDS
    : Math.min(
        MAX_ROUNDS,
        rounds.length + Math.ceil(Array.from(items.values()).filter(available).length / ROUND_SIZE),
      );
  const lastRound = round && rounds.length >= totalRounds;
  const canRefine = ready && !needsRefresh && rounds.length < totalRounds;
  const roundFailed = requestingRound && isFetchNextPageError && ready;
  const lockPicks = needsRefresh || submit.isPending || (requestingRound && isFetchingNextPage);

  // A page can supply several rounds. Use unseen cards first, then include
  // unpicked titles from the grid if the library is running out.
  async function refine() {
    if (!canRefine) return;
    const picks = Array.from(selected.values());
    const fresh = new Map<string, SectionItem>();
    for (const [id, item] of items) {
      if (!browsed.has(id) && available(item)) fresh.set(id, item);
    }
    if (
      hasNextPage &&
      tastePool(Array.from(fresh.values()), picks, ROUND_SIZE).length < ROUND_SIZE
    ) {
      setRequestingRound(true);
      const result = await fetchNextPage();
      if (result.isError || !result.data) return;
      for (const item of result.data.pages.at(-1)?.items ?? []) {
        if (!browsed.has(item.content_id) && available(item)) fresh.set(item.content_id, item);
      }
    }
    setRequestingRound(false);
    const pool = Array.from(fresh.values());
    if (tastePool(pool, picks, ROUND_SIZE).length < ROUND_SIZE) {
      for (const item of browsed.values()) if (available(item)) pool.push(item);
    }
    const next = tasteRound(pool, picks, rounds);
    if (next.ids.length) {
      readyToFocus.current = true;
      setRounds([...rounds, next]);
    }
  }

  useEffect(() => {
    if (readyToFocus.current) {
      readyToFocus.current = false;
      heading.current?.focus();
    }
  }, [rounds]);

  // Picks can change while the next read is in flight. Rank only the
  // newly appended cards, using the selections at the time they arrive.
  const latestPicks = useRef(selected);
  useLayoutEffect(() => {
    latestPicks.current = selected;
  }, [selected]);
  const moreToBrowse = items.size > browsed.size || hasNextPage;
  const browseMore = useCallback(async () => {
    const pool = new Map<string, SectionItem>();
    for (const [id, item] of items) {
      if (!browsed.has(id)) pool.set(id, item);
    }
    // A page can have too few alternatives once excess anime is set
    // aside. Read at most one extra page, even in an anime-only library.
    for (let read = 0; hasNextPage && read < 2; read++) {
      const picks = Array.from(latestPicks.current.values());
      const buffered = tastePool(Array.from(pool.values()), picks, TASTE_SEED_PAGE_SIZE).length;
      const needChoice = read === 0 && picks.length > 0 && buffered === pool.size;
      if (buffered >= TASTE_SEED_PAGE_SIZE + Number(needChoice)) break;
      const result = await fetchNextPage({ cancelRefetch: false });
      if (result.isError || !result.data) return;
      const page = result.data.pages.at(-1);
      for (const item of page?.items ?? []) {
        if (!browsed.has(item.content_id)) pool.set(item.content_id, item);
      }
      if (!page?.next_cursor || !page.items.length) break;
    }
    const next = tasteBrowseBatch(
      Array.from(pool.values()),
      Array.from(latestPicks.current.values()),
      TASTE_SEED_PAGE_SIZE,
    );
    setBrowseOrder([...browsed.keys(), ...next.map((item) => item.content_id)]);
  }, [browsed, items, hasNextPage, fetchNextPage]);

  // A page can hydrate to no cards the profile may see. Keep paging until a
  // card shows up or the catalog runs out, instead of settling on the empty
  // state; the sentinel below only exists once cards render.
  const loadFailed = isError || isPaused;
  const waitingForCards = items.size === 0 && hasNextPage && !loadFailed;
  useEffect(() => {
    if (!waitingForCards || isFetching || submit.isPending) return;
    void fetchNextPage();
  }, [fetchNextPage, isFetching, submit.isPending, waitingForCards]);

  // Infinite-scroll trigger: load the next page when sentinel becomes visible.
  const sentinelRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    const sentinel = sentinelRef.current;
    if (!sentinel || round || !moreToBrowse || isFetching || loadFailed || lockPicks) return;
    const observer = new IntersectionObserver(
      (entries) => {
        if (entries[0]?.isIntersecting) {
          void browseMore();
        }
      },
      { root: sentinel.closest("main"), rootMargin: "400px 0px" },
    );
    observer.observe(sentinel);
    return () => observer.disconnect();
  }, [browseMore, moreToBrowse, isFetching, loadFailed, round, lockPicks]);

  // Preserve the baseline the viewer actually edited. Later ranking
  // changes and cards with missing user state cannot erase that intent.
  const toggle = useCallback(
    (contentId: string, picked: boolean) => {
      setUserToggles((prev) => {
        const item = prev.get(contentId)?.item ?? items.get(contentId);
        if (!item) return prev;
        const next = new Map(prev);
        next.delete(contentId);
        next.set(contentId, { item, picked });
        return next;
      });
    },
    [items],
  );

  // The tour saves completion for this profile before opening the picker.
  const handleSkip = () => navigate(exitPath, { replace: true });

  // Read current membership before retrying. A matching favorite may
  // have come from another device, so don't count it as our own write.
  function refreshAfterSave() {
    if (!saveError || checkFavorites.isPending) return;
    checkFavorites.mutate(saveError.unconfirmed, {
      onSuccess(membership) {
        setUserToggles(
          (prev) => new Map([...prev].filter(([id, edit]) => membership.get(id) !== edit.picked)),
        );
        submit.reset();
      },
      onError: () => toast.error(t("web.item.toast.refreshFailed")),
    });
  }

  const handleSubmit = useCallback(async () => {
    if (selected.size < MIN_PICKS) {
      toast.error(t("web.home.tasteSeed.minPicks", { count: MIN_PICKS }));
      return;
    }
    // Save explicit changes only, even when a round loaded unseen favorites.
    const add: string[] = [];
    const remove: string[] = [];
    for (const [id, { item, picked }] of userToggles) {
      if (picked !== Boolean(item.user_state?.is_favorite)) {
        (picked ? add : remove).push(id);
      }
    }

    if (add.length === 0 && remove.length === 0) {
      navigate(donePath, { replace: true });
      return;
    }

    try {
      const result = await submit.mutateAsync({ add, remove });
      if (!profile || !isCapturedProfileAuthorityActive(profile)) return;
      if (result.added > 0 || result.removed === 0) {
        toast.success(t("web.home.tasteSeed.added", { count: result.added }));
      }
      if (result.removed > 0) {
        toast.success(t("web.common.toast.favorites.removed"));
      }
      navigate(donePath, { replace: true });
    } catch (err) {
      if (err instanceof TasteSeedSaveError) {
        // Completed round picks now come from server state. Keep them in
        // the grid, and only retry edits that have not been acknowledged.
        setBrowseOrder([...new Set([...browsed.keys(), ...selected.keys()])]);
        setUserToggles((prev) => new Map([...prev].filter(([id]) => !err.confirmed.has(id))));
      } else {
        toast.error(readableErrorText(err, t("web.home.tasteSeed.saveFailed")));
      }
    }
  }, [selected, browsed, userToggles, submit, navigate, donePath, profile, t]);

  const status = !selected.size
    ? t("web.home.tasteSeed.prompt", { count: MIN_PICKS })
    : ready
      ? t("web.home.tasteSeed.selectedCount", { count: selected.size })
      : t("web.home.tasteSeed.selectedCountMore", {
          remaining: MIN_PICKS - selected.size,
          count: selected.size,
        });

  const doneButton = (
    <Button
      className={lastRound ? "min-h-10 rounded-full px-5" : "min-w-20"}
      onClick={handleSubmit}
      disabled={!ready || submit.isPending || needsRefresh}
    >
      {submit.isPending ? (
        <>
          <Loader2 className="size-4 motion-safe:animate-spin" aria-hidden="true" />
          {t("web.home.tasteSeed.saving")}
        </>
      ) : (
        <>
          {ready && <Check className="size-4" aria-hidden="true" />}
          {t("web.home.tasteSeed.done")}
        </>
      )}
    </Button>
  );

  return (
    <div className="flex h-[calc(100dvh-var(--impersonation-banner-height))] flex-col">
      <header className="border-border shrink-0 border-b">
        <div className="mx-auto flex max-w-6xl flex-wrap items-center gap-x-2 gap-y-3 px-4 py-4 sm:px-6 md:gap-x-6 md:py-5">
          <div className="min-w-0 basis-full md:flex-1">
            <h1 className="flex items-center gap-2 text-xl font-bold tracking-tight sm:text-2xl">
              <Sparkles className="text-primary size-5 shrink-0" aria-hidden="true" />
              {t("web.home.tasteSeed.title")}
            </h1>
            <p role="status" className="text-muted-foreground mt-1 text-xs text-pretty sm:text-sm">
              {status}
            </p>
          </div>
          <PickPreview
            picks={Array.from(selected.values()).slice(-MIN_PICKS)}
            disabled={lockPicks}
            onToggle={toggle}
          />
          <div className="ms-auto flex items-center gap-1 sm:gap-2">
            <Button
              variant="ghost"
              className="px-2 sm:px-3"
              onClick={handleSkip}
              disabled={submit.isPending}
            >
              {isReturning ? t("common.cancel") : t("web.home.tasteSeed.skip")}
            </Button>
            {!lastRound && doneButton}
          </div>
        </div>
      </header>

      {saveError && data && (
        <SaveProgress
          error={saveError}
          items={items}
          edits={userToggles}
          onRefresh={refreshAfterSave}
          refreshing={checkFavorites.isPending}
        />
      )}
      <main className={cn("min-h-32 overflow-y-auto", round ? "flex-initial" : "flex-1")}>
        <div className={cn("mx-auto max-w-6xl px-4 py-5 sm:px-6", round && "max-w-5xl pb-3")}>
          <h2
            ref={heading}
            tabIndex={-1}
            className={
              round
                ? "mb-4 flex scroll-mt-5 flex-wrap items-center gap-2 text-lg font-semibold tracking-tight outline-none"
                : "sr-only"
            }
          >
            {round ? (
              <>
                {t("web.recommendations.moreLikeThis")}
                <span className="order-last flex basis-full flex-wrap gap-2 sm:order-none sm:ms-2 sm:basis-auto">
                  {round.genres.map((genre) => (
                    <bdi
                      key={genre}
                      className="bg-muted text-muted-foreground rounded-full px-3 py-1 text-xs font-medium"
                    >
                      {genre}
                    </bdi>
                  ))}
                </span>
                <span className="text-muted-foreground ms-auto inline-flex items-center gap-2 text-xs font-medium tracking-normal tabular-nums">
                  <span aria-hidden="true" className="flex gap-1">
                    {Array.from({ length: totalRounds }, (_, i) => (
                      <span
                        key={i}
                        className={cn(
                          "h-1 w-4 rounded-full sm:w-6",
                          i < rounds.length ? "bg-primary" : "bg-border",
                        )}
                      />
                    ))}
                  </span>
                  {t("web.ui.stepDialog.stepCount", { step: rounds.length, total: totalRounds })}
                </span>
              </>
            ) : (
              t("web.home.tasteSeed.gridLabel")
            )}
          </h2>
          {cards.length > 0 && (
            <div
              role="group"
              aria-label={t(
                round ? "web.recommendations.moreLikeThis" : "web.home.tasteSeed.gridLabel",
              )}
              className={cn(gridClasses, round && "md:grid-cols-4 lg:grid-cols-6 xl:grid-cols-6")}
            >
              {cards.map((item, index) => (
                <TasteSeedCard
                  key={item.content_id}
                  item={item}
                  priority={index < 3}
                  selected={selected.has(item.content_id)}
                  disabled={lockPicks}
                  onToggle={toggle}
                />
              ))}
            </div>
          )}
          {loadFailed && !roundFailed ? (
            <RefreshFailedNotice
              className="my-5"
              message={t("web.recommendations.loadFailed")}
              error={error}
              retrying={isFetching}
              onRetry={() => void (isFetchNextPageError ? browseMore() : refetch())}
            />
          ) : isPending || waitingForCards ? (
            <TasteSeedGridSkeleton />
          ) : items.size === 0 ? (
            <div className="text-muted-foreground flex flex-col items-center gap-3 py-24 text-center">
              <p className="text-base font-medium">{t("web.home.tasteSeed.emptyTitle")}</p>
              <p className="text-sm">{t("web.home.tasteSeed.emptyBody")}</p>
              <Button variant="ghost" className="mt-4" onClick={handleSkip}>
                {t("web.home.tasteSeed.continue")}
              </Button>
            </div>
          ) : !round ? (
            <div
              ref={sentinelRef}
              className="text-muted-foreground flex min-h-12 items-center justify-center gap-2 py-5 text-sm"
            >
              {isFetchingNextPage ? (
                <>
                  <Loader2 className="size-4 motion-safe:animate-spin" aria-hidden="true" />
                  {t("web.home.tasteSeed.loadingMore")}
                </>
              ) : !moreToBrowse && !isFetching ? (
                t("web.home.tasteSeed.end")
              ) : null}
            </div>
          ) : null}
        </div>
      </main>
      {(round || canRefine) && (
        <footer
          className={cn(
            "motion-safe:animate-in motion-safe:slide-in-from-bottom-2 motion-safe:fade-in flex shrink-0 flex-wrap items-center justify-center gap-2 px-4 pt-3 pb-[max(0.75rem,env(safe-area-inset-bottom))]",
            !round && "border-border border-t",
          )}
        >
          {round && (
            <Button
              className="rounded-full"
              variant="ghost"
              disabled={submit.isPending || isFetchingNextPage}
              onClick={() => {
                setRequestingRound(false);
                readyToFocus.current = true;
                // Keep every round pick available for review and undo,
                // including those beyond the three header thumbnails.
                if (rounds.length === 1) {
                  setBrowseOrder([...new Set([...browsed.keys(), ...selected.keys()])]);
                }
                setRounds(rounds.slice(0, -1));
              }}
            >
              <ArrowLeft aria-hidden="true" className="rtl:rotate-180" />
              {t("common.back")}
            </Button>
          )}
          {lastRound ? (
            doneButton
          ) : roundFailed ? (
            <RefreshFailedNotice
              className="py-1"
              message={t("web.recommendations.loadFailed")}
              error={error}
              retrying={isFetching || submit.isPending}
              onRetry={refine}
            />
          ) : (
            canRefine && (
              <Button
                size="lg"
                className="h-auto min-h-10 max-w-full rounded-full whitespace-normal"
                onClick={refine}
                disabled={isFetching || submit.isPending}
              >
                {requestingRound && isFetchingNextPage ? (
                  <Loader2 className="motion-safe:animate-spin" aria-hidden="true" />
                ) : (
                  !round && <Sparkles aria-hidden="true" />
                )}
                {round ? t("web.onboarding.tour.next") : t("web.settings.personalize.refineTitle")}
                <ArrowRight aria-hidden="true" className="rtl:rotate-180" />
              </Button>
            )
          )}
        </footer>
      )}
    </div>
  );
}

const gridClasses =
  "grid grid-cols-3 gap-x-3 gap-y-5 sm:grid-cols-4 sm:gap-x-4 md:grid-cols-5 lg:grid-cols-6 xl:grid-cols-7";

function SaveProgress({
  error,
  items,
  edits,
  onRefresh,
  refreshing,
}: {
  error: TasteSeedSaveError;
  items: Map<string, SectionItem>;
  edits: Map<string, PickEdit>;
  onRefresh: () => void;
  refreshing: boolean;
}) {
  const t = useT();
  function group(label: string, ids: readonly string[], count = ids.length) {
    if (!count) return null;
    const summary = [label, numberText(count)].join(" · ");
    const titles = ids.flatMap((id) => items.get(id) ?? edits.get(id)?.item ?? []);
    if (titles.length !== count) return <p>{summary}</p>;
    return (
      <details>
        <summary className="cursor-pointer">{summary}</summary>
        <ul>
          {titles.map((item) => (
            <li key={item.content_id} dir="auto">
              {item.title}
            </li>
          ))}
        </ul>
      </details>
    );
  }

  const confirmed = [...error.confirmed];
  return (
    <div
      role="alert"
      className="bg-destructive/10 max-h-[25dvh] shrink-0 overflow-auto px-4 py-3 text-sm"
    >
      <div className="mx-auto max-w-6xl">
        {error.unconfirmed.length ? (
          <div className="flex items-start justify-between gap-2">
            {group(
              [t("web.catalog.page.favorites"), t("web.watchTogether.hub.recentUnknown")].join(
                " · ",
              ),
              error.unconfirmed,
            )}
            <Button size="sm" variant="outline" disabled={refreshing} onClick={onRefresh}>
              {t("web.settings.sessions.refresh")}
            </Button>
          </div>
        ) : (
          <p className="font-medium">
            {readableErrorText(error.cause, t("web.home.tasteSeed.saveFailed"))}
          </p>
        )}
        {group(
          t("web.common.toast.favorites.added"),
          confirmed.flatMap(([id, saved]) => (saved ? [id] : [])),
          error.added,
        )}
        {group(
          t("web.common.toast.favorites.removed"),
          confirmed.flatMap(([id, saved]) => (saved ? [] : [id])),
          error.removed,
        )}
      </div>
    </div>
  );
}

type TogglePick = (contentId: string, picked: boolean) => void;

function PickPreview({
  picks,
  disabled,
  onToggle,
}: {
  picks: SectionItem[];
  disabled: boolean;
  onToggle: TogglePick;
}) {
  const t = useT();
  return (
    <div className="flex items-center gap-1.5">
      <span className="text-muted-foreground me-1 text-xs font-medium max-[355px]:sr-only">
        {t("web.catalog.page.favorites")}
      </span>
      {Array.from({ length: MIN_PICKS }, (_, i) => {
        const item = picks[i];
        const slot = "flex h-10 w-7 shrink-0 items-center justify-center rounded-md md:h-12 md:w-8";
        return item ? (
          <button
            key={item.content_id}
            type="button"
            aria-label={t("web.home.tasteSeed.deselectTitle", { title: item.title })}
            disabled={disabled}
            onClick={() => onToggle(item.content_id, false)}
            className={cn(
              slot,
              "group bg-muted focus-visible:outline-ring motion-safe:animate-in motion-safe:zoom-in-75 relative overflow-hidden shadow-sm focus-visible:outline-2 focus-visible:outline-offset-2 motion-safe:duration-200",
            )}
          >
            <Heart className="size-3.5 fill-red-500 text-red-500" aria-hidden="true" />
            {item.poster_url && (
              <img
                key={item.poster_url}
                src={item.poster_url}
                alt=""
                onError={(event) => {
                  event.currentTarget.hidden = true;
                }}
                className="absolute inset-0 size-full object-cover"
              />
            )}
            <span
              aria-hidden="true"
              className="absolute inset-0 grid place-items-center bg-black/60 text-white opacity-0 group-hover:opacity-100 group-focus-visible:opacity-100"
            >
              <X className="size-4" />
            </span>
          </button>
        ) : (
          <span
            key={`empty-${i}`}
            className={cn(
              slot,
              "border-muted-foreground/40 bg-muted/40 text-muted-foreground border border-dashed",
            )}
            aria-hidden="true"
          >
            <Heart className="size-3.5" />
          </span>
        );
      })}
    </div>
  );
}

const TasteSeedCard = memo(function TasteSeedCard({
  item,
  priority,
  selected,
  disabled,
  onToggle,
}: {
  item: SectionItem;
  priority: boolean;
  selected: boolean;
  disabled: boolean;
  onToggle: TogglePick;
}) {
  const t = useT();
  const type = t(
    item.type === "series" ? "web.detail.hero.typeSeries" : "web.detail.hero.typeMovie",
  );
  return (
    <button
      type="button"
      aria-pressed={selected}
      disabled={disabled}
      onClick={() => onToggle(item.content_id, !selected)}
      className="group focus-visible:outline-ring min-w-0 scroll-my-4 rounded-xl text-start focus-visible:outline-2 focus-visible:outline-offset-4 motion-safe:transition-transform motion-safe:hover:-translate-y-0.5 motion-safe:active:scale-[0.97]"
    >
      <div
        className={cn(
          "rounded-xl",
          selected && "ring-offset-background ring-2 ring-red-400 ring-offset-2",
        )}
      >
        <MediaCardArtwork
          src={item.poster_url}
          alt=""
          mediaType={item.type}
          thumbhash={item.poster_thumbhash}
          priority={priority}
          lazy
          scrim="none"
        >
          <span
            aria-hidden="true"
            className={cn(
              "absolute end-2 top-2 flex size-7 items-center justify-center rounded-full text-white shadow-sm",
              selected ? "bg-red-500" : "bg-black/55 group-hover:bg-black/75",
            )}
          >
            <Heart
              className={cn(
                "size-4 motion-safe:transition-transform",
                selected && "scale-110 fill-current",
              )}
            />
          </span>
        </MediaCardArtwork>
      </div>
      <span dir="auto" className={cn(MEDIA_CARD_TITLE_CLASS, "mt-2 max-sm:text-xs")}>
        {item.title}
      </span>
      <span className={cn(MEDIA_CARD_META_CLASS, "mt-0.5 tracking-normal normal-case")}>
        {item.year ? [type, numberText(item.year)].join(" · ") : type}
      </span>
    </button>
  );
});

function TasteSeedGridSkeleton() {
  return (
    <div aria-hidden="true" className={gridClasses}>
      {Array.from({ length: 24 }).map((_, i) => (
        <div key={i} className="motion-safe:animate-pulse">
          <div className="bg-muted/50 aspect-[2/3] rounded-xl" />
          <div className="bg-muted/50 mt-2 h-4 w-2/3 rounded sm:h-5" />
          <div className="bg-muted/50 mt-1 h-3 w-1/2 rounded" />
        </div>
      ))}
    </div>
  );
}
