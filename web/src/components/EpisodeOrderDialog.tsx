// Per-series episode order in one dialog: which provider and order number the
// show and which order its file names follow (the header), and how its seasons
// are laid out: as the order lists them, as one season, or arranged by hand.
// Opened from the series page's Manage → Episode Order (admins and metadata
// curators).
import { lazy, Suspense, useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { ChevronRight, History, Loader2 } from "lucide-react";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import {
  EpisodeOrderSeasonsView,
  Notice,
  SavedNotAppliedNotice,
} from "@/components/EpisodeOrderSeasonsView";
import {
  FilesPicker,
  LayoutSwitch,
  OrderPicker,
  type Draft,
  type Source,
} from "@/components/EpisodeOrderPickers";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";

const SeasonArranger = lazy(() =>
  import("@/components/SeasonArranger").then((module) => ({ default: module.SeasonArranger })),
);
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  isEpisodeOrderConflict,
  isRenumberFailure,
  storedDespiteError,
  useCustomSeasons,
  useEpisodeOrder,
  useSaveEpisodeOrder,
  type EpisodeOrderChoice,
} from "@/hooks/queries/episodeOrder";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT } from "@/i18n";
import {
  asProvider,
  bestTitledFiles,
  chosenOrderLabel,
  episodeOrderSummary,
  fileOrderLabel,
  type FileOrder,
  type Provider,
} from "@/lib/seriesOrdering";
import { PINNED_FOOTER_CLASS } from "@/pages/admin-settings/touchClasses";
import { cn } from "@/lib/utils";

/** The provider that numbers the series under draft. */
function structureOf(draft: Pick<Draft, "source">, libraryProvider: Provider): Provider {
  return draft.source === "library" ? libraryProvider : draft.source;
}

/** Files named in the order itself only mean something with an order ID. */
function normalized(draft: Draft, libraryProvider: Provider): Draft {
  return draft.files === "order" && (draft.source === "library" || draft.orderId === "")
    ? { ...draft, files: structureOf(draft, libraryProvider) }
    : draft;
}

function draftOf(choice: EpisodeOrderChoice, libraryProvider: Provider): Draft {
  const source: Source =
    choice.provider === "tvdb" || choice.provider === "tmdb" ? choice.provider : "library";
  const files: FileOrder =
    choice.file_order === "order" || choice.file_order === "tvdb" || choice.file_order === "tmdb"
      ? choice.file_order
      : structureOf({ source }, libraryProvider);
  return normalized(
    {
      source,
      orderId: choice.order_id,
      files,
      layout:
        choice.layout === "absolute" || choice.layout === "custom" ? choice.layout : "seasons",
    },
    libraryProvider,
  );
}

function choiceOf(draft: Draft, libraryProvider: Provider): EpisodeOrderChoice {
  const structure = structureOf(draft, libraryProvider);
  return {
    provider: draft.source === "library" ? "" : draft.source,
    order_id: draft.source === "library" ? "" : draft.orderId,
    file_order: draft.files === structure ? "" : draft.files,
    layout: draft.layout,
  };
}

/** Whether two choices start from the same order and file naming. */
const sameBase = (a: EpisodeOrderChoice, b: EpisodeOrderChoice) =>
  a.provider === b.provider && a.order_id === b.order_id && a.file_order === b.file_order;

export default function EpisodeOrderDialog({
  contentId,
  title,
  open,
  onOpenChange,
}: {
  contentId: string;
  title: string;
  open: boolean;
  onOpenChange: (open: boolean) => void;
}) {
  // Mounted only while open, so every opening starts from the saved order.
  if (!open) return null;
  return <Editor contentId={contentId} title={title} onClose={() => onOpenChange(false)} />;
}

type Confirm =
  | { kind: "draft"; next: Draft; autoFiles: boolean }
  | { kind: "startOver" }
  | { kind: "close" }
  | { kind: "apply" };

function Editor({
  contentId,
  title,
  onClose,
}: {
  contentId: string;
  title: string;
  onClose: () => void;
}) {
  const t = useT();
  const queryClient = useQueryClient();
  const stateQuery = useEpisodeOrder(contentId, true);
  const state = stateQuery.data;
  const [edited, setEdited] = useState<Draft | null>(null);
  const libraryProvider = asProvider(state?.library_provider);
  const saved = state ? draftOf(state.choice, libraryProvider) : null;
  const draft = edited ?? saved;
  const choice = draft ? choiceOf(draft, libraryProvider) : undefined;
  const savedChoice = saved ? choiceOf(saved, libraryProvider) : undefined;
  const custom = draft?.layout === "custom";
  const structure = draft ? structureOf(draft, libraryProvider) : libraryProvider;

  // The arranger has unsaved edits: changing the order, starting over or
  // closing asks first. It stays mounted while edited, so switching layouts
  // back and forth keeps them.
  const [arrangerEdited, setArrangerEdited] = useState(false);
  const [confirm, setConfirm] = useState<Confirm | null>(null);
  const [restarts, setRestarts] = useState(0);
  // A drag in the arranger is on: Escape cancels it, not the dialog.
  const dragActive = useRef(false);
  // A save someone else's change refused (the validator to replace it with
  // comes along), or one the server stored without renumbering the series.
  const [etagOverride, setETagOverride] = useState<string | null>(null);
  const [notice, setNotice] = useState<"conflict" | "savedNotApplied" | null>(null);
  // The admin chose the file naming; a new order no longer picks it.
  const [filesChosen, setFilesChosen] = useState(false);
  // A new order was picked: once its fits load, the file naming whose titles
  // agree with it most replaces the provisional "order".
  const [autoFiles, setAutoFiles] = useState(false);
  const [showFiles, setShowFiles] = useState(false);

  const save = useSaveEpisodeOrder(contentId, title);
  const changed = !!choice && JSON.stringify(choice) !== JSON.stringify(savedChoice);
  useReportUnsavedChanges(arrangerEdited || changed);

  // The stored arrangement opens when it was made from the chosen order;
  // another order, or a start over, builds a fresh one from its seasons.
  const arrangerOn = custom || arrangerEdited;
  // The chosen order's own seasons load with the dialog: the read-only
  // layouts show them, a fresh arrangement starts from them, and they say how
  // the files fit. The stored arrangement loads once Custom is in view, or
  // about to be (hover, focus).
  const [storedWanted, setStoredWanted] = useState(state?.choice.layout === "custom");
  const stored = useCustomSeasons(contentId, storedWanted || custom, null);
  // Switched to Custom before the stored arrangement arrived: it reopens on
  // its own order when it does, unless the order changed meanwhile.
  const [reopenPending, setReopenPending] = useState(false);
  // The read-only layout Custom was opened from stays on screen, dimmed,
  // until the arrangement can show.
  const [heldLayout, setHeldLayout] = useState<"seasons" | "absolute" | null>(null);
  if (reopenPending && stored.data) {
    setReopenPending(false);
    if (stored.data.saved && draft?.layout === "custom" && !arrangerEdited)
      setEdited({ ...draftOf(stored.data.choice, libraryProvider), layout: "custom" });
  }
  // Cached arrangements carry the revision of when they loaded; a later
  // opening loads them again.
  useEffect(
    () => () => queryClient.removeQueries({ queryKey: ["custom-seasons", contentId] }),
    [queryClient, contentId],
  );
  const orderBase: EpisodeOrderChoice | null = choice ? { ...choice, layout: "custom" } : null;
  const fresh = useCustomSeasons(contentId, orderBase !== null, orderBase);
  // The same read, keeping the last order's fits on screen while another's load.
  const fitsQuery = useCustomSeasons(contentId, orderBase !== null, orderBase, true);
  const fits = fitsQuery.data;
  if (autoFiles && fits && !fitsQuery.isPlaceholderData && draft) {
    setAutoFiles(false);
    const best = bestTitledFiles(fits, draft.files, structure);
    if (best && best !== draft.files) setEdited({ ...draft, files: best });
  }
  const startFrom =
    stored.data && (restarts > 0 || !sameBase(stored.data.choice, orderBase ?? stored.data.choice))
      ? orderBase
      : null;
  const arrangement = startFrom ? fresh.data : stored.data;
  const arrangementFailed = stored.isError || fresh.isError;
  // The arranger keeps showing the last arrangement, dimmed, while the next
  // one loads, instead of blanking the dialog.
  const arrangerKey = `${restarts}:${JSON.stringify(startFrom)}`;
  const [shownArrangement, setShownArrangement] = useState<{
    key: string;
    data: NonNullable<typeof arrangement>;
  } | null>(null);
  if (arrangement && shownArrangement?.key !== arrangerKey)
    setShownArrangement({ key: arrangerKey, data: arrangement });
  const arrangementSwitching = !!shownArrangement && shownArrangement.key !== arrangerKey;

  function update(patch: Partial<Draft>) {
    if (!draft) return;
    let next = { ...draft, ...patch };
    // A non-default order reads its files in that order at first.
    const pickedOrder =
      patch.orderId !== undefined && patch.orderId !== "" && patch.orderId !== draft.orderId;
    const pickFiles = pickedOrder && !filesChosen && patch.files === undefined;
    if (pickFiles) next.files = "order";
    next = normalized(next, libraryProvider);
    // Switching to Custom reopens a saved arrangement on the order it was
    // made from; changing Based on afterwards starts over.
    const toCustom = patch.layout === "custom" && draft.layout !== "custom";
    if (toCustom && stored.data?.saved)
      next = { ...draftOf(stored.data.choice, libraryProvider), layout: "custom" };
    // Only a real change settles a pending reopen: clicking Custom again
    // while it loads keeps waiting for the saved arrangement.
    if (toCustom) {
      setReopenPending(!stored.data);
      setHeldLayout(draft.layout === "absolute" ? "absolute" : "seasons");
    } else if (JSON.stringify(next) !== JSON.stringify(draft)) setReopenPending(false);
    const baseChanged = !!choice && !sameBase(choiceOf(next, libraryProvider), choice);
    if (arrangerEdited && baseChanged) setConfirm({ kind: "draft", next, autoFiles: pickFiles });
    else {
      setEdited(next);
      if (patch.orderId !== undefined || patch.source !== undefined) setAutoFiles(pickFiles);
    }
  }

  function chooseFiles(files: FileOrder) {
    setFilesChosen(true);
    setAutoFiles(false);
    update({ files });
  }

  function startOver() {
    setArrangerEdited(false);
    setRestarts((n) => n + 1);
  }

  function requestClose() {
    if (arrangerEdited || changed) setConfirm({ kind: "close" });
    else onClose();
  }

  // Applying a read-only layout drops arranger edits kept behind it.
  function requestApply() {
    if (arrangerEdited) setConfirm({ kind: "apply" });
    else apply();
  }

  function apply() {
    if (!choice || !state) return;
    const sentETag = etagOverride ?? state.etag;
    const sent = choice;
    setNotice(null);
    save.mutate(
      { etag: sentETag, body: sent, onSaved: onClose },
      {
        onError: async (err) => {
          // The save landed and the dialog closed; the toast reports the rest.
          if (isRenumberFailure(err)) return;
          // Someone saved in between: the draft stays, and applying again
          // replaces their choice.
          if (isEpisodeOrderConflict(err)) {
            if (err.currentETag) setETagOverride(err.currentETag);
            setNotice("conflict");
            return;
          }
          const storedETag = await storedDespiteError(queryClient, contentId, sentETag, sent);
          if (storedETag) {
            setETagOverride(storedETag);
            setNotice("savedNotApplied");
            return;
          }
          toast.error(t("web.item.episodeOrder.saveFailed"));
        },
      },
    );
  }

  const unplaced = fits ? fits.file_count - fits.matched_files : 0;
  const orderLabel = state && draft ? chosenOrderLabel(t, state, draft, structure) : "";
  // The file naming shows in full once it is not the order's own, and stays
  // so; otherwise one line says what it is. How the files fit plays no part,
  // so the header keeps its shape when the fits load: the preview warns about
  // files that don't fit and offers a better reading.
  const filesMatter = showFiles || (!!draft && draft.files !== structure);
  if (filesMatter && !showFiles) setShowFiles(true);

  return (
    <Dialog open onOpenChange={(next) => !next && requestClose()}>
      <DialogContent
        className={cn(
          "flex max-w-[min(1760px,calc(100vw-3rem))] flex-col gap-0 overflow-hidden p-0 sm:max-w-[min(1760px,calc(100vw-3rem))] md:h-[min(calc(100dvh-3rem),1080px)]",
          // Below sm it fills the screen and scrolls as one page.
          "max-sm:inset-0 max-sm:h-dvh max-sm:max-h-none max-sm:w-dvw max-sm:max-w-none max-sm:translate-x-0 max-sm:translate-y-0 max-sm:overflow-y-auto max-sm:rounded-none max-sm:border-0",
        )}
        showCloseButton
        // Radix hears Escape first, on the document: Escape that ends a drag
        // or leaves a season's name field is theirs, not the dialog's.
        onEscapeKeyDown={(e) => {
          const target = e.target instanceof Element ? e.target : null;
          if (dragActive.current || target?.closest("[data-escape-local]")) e.preventDefault();
        }}
      >
        <UnsavedChangesGuard />
        <DialogHeader className="border-border/10 shrink-0 flex-col items-stretch gap-x-4 gap-y-3 border-b px-5 py-3.5 text-start max-sm:pt-[calc(0.875rem+env(safe-area-inset-top))] sm:flex-row sm:flex-wrap sm:items-start sm:pe-12">
          <div className="min-w-[10rem] space-y-0.5 max-sm:pe-8 sm:py-1">
            <DialogTitle className="text-[0.9375rem] font-semibold">
              {t("web.item.episodeOrder.title")}
            </DialogTitle>
            <p className="text-muted-foreground truncate text-xs">{title}</p>
            <DialogDescription className="sr-only">
              {t("web.item.episodeOrder.description")}
            </DialogDescription>
          </div>
          {state && draft && (
            <div className="flex min-w-0 flex-1 flex-wrap items-start gap-2.5">
              <OrderPicker
                state={state}
                draft={draft}
                structure={structure}
                fits={fits}
                onChange={update}
              />
              {filesMatter ? (
                <FilesPicker
                  draft={draft}
                  structure={structure}
                  orderLabel={orderLabel}
                  fits={fits}
                  onChange={chooseFiles}
                />
              ) : (
                <button
                  type="button"
                  onClick={() => setShowFiles(true)}
                  className="text-muted-foreground hover:text-foreground group flex min-h-9 items-center gap-1.5 self-center rounded-lg px-2 text-start text-xs"
                >
                  <span>
                    {t("web.item.episodeOrder.files.compact", {
                      naming: fileOrderLabel(t, draft.files, orderLabel),
                    })}
                  </span>
                  <span className="text-primary flex items-center font-medium group-hover:underline">
                    {t("web.item.episodeOrder.change")}
                    <ChevronRight className="size-3.5 rtl:rotate-180" aria-hidden="true" />
                  </span>
                </button>
              )}
              <LayoutSwitch
                layout={draft.layout}
                structure={structure}
                onChange={(layout) => update({ layout })}
                onCustomIntent={() => setStoredWanted(true)}
              />
            </div>
          )}
        </DialogHeader>

        {!custom && notice && (
          <div className="shrink-0 px-5 pt-4">
            {notice === "conflict" ? (
              <Notice
                tone="warn"
                title={
                  // Once the order saved meanwhile has loaded, the note names it.
                  !state || stateQuery.isFetching || stateQuery.isRefetchError
                    ? t("web.item.episodeOrder.conflictInline")
                    : t("web.item.episodeOrder.conflictInlineNow", {
                        order: episodeOrderSummary(t, state),
                      })
                }
              />
            ) : (
              <SavedNotAppliedNotice contentId={contentId} onRefreshing={onClose} />
            )}
          </div>
        )}

        {!state || !draft ? (
          <div className="text-muted-foreground flex flex-1 items-center justify-center gap-2 p-10 text-sm">
            {stateQuery.isError ? (
              t("web.item.episodeOrder.order.failed")
            ) : (
              <Loader2 className="size-4 animate-spin" aria-hidden="true" />
            )}
          </div>
        ) : (
          <>
            {(!custom || (heldLayout && !shownArrangement && !arrangementFailed)) && (
              <EpisodeOrderSeasonsView
                contentId={contentId}
                choice={custom && heldLayout ? { ...choice!, layout: heldLayout } : choice!}
                busy={custom}
                structure={structure}
                files={draft.files}
                orderLabel={orderLabel}
                onReadFilesAs={chooseFiles}
              />
            )}
            {custom &&
              ((!shownArrangement && (!heldLayout || arrangementFailed)) ||
                (arrangementSwitching && arrangementFailed)) && (
                <div className="text-muted-foreground flex flex-1 items-center justify-center gap-2 p-10 text-sm">
                  {arrangementFailed ? (
                    t("web.item.arrangeSeasons.failed")
                  ) : (
                    <Loader2 className="size-5 animate-spin" aria-hidden="true" />
                  )}
                </div>
              )}
            {arrangerOn && shownArrangement && !(arrangementSwitching && arrangementFailed) && (
              <Suspense
                fallback={
                  <div className="text-muted-foreground flex flex-1 items-center justify-center p-10">
                    <Loader2 className="size-5 animate-spin" aria-hidden="true" />
                  </div>
                }
              >
                <SeasonArranger
                  // A start over or another base order starts from new data.
                  key={shownArrangement.key}
                  contentId={contentId}
                  title={title}
                  data={shownArrangement.data}
                  busy={arrangementSwitching}
                  dirtyFromStart={startFrom !== null || state.choice.layout !== "custom"}
                  hidden={!custom}
                  onDirtyChange={setArrangerEdited}
                  onDragActiveChange={(active) => (dragActive.current = active)}
                  onStartOver={() =>
                    arrangerEdited ? setConfirm({ kind: "startOver" }) : startOver()
                  }
                  onCancel={requestClose}
                  onDone={onClose}
                />
              </Suspense>
            )}
          </>
        )}

        {!custom && (
          <div
            className={cn(
              "border-border/10 flex shrink-0 flex-col gap-3 border-t px-5 py-3.5 sm:flex-row sm:items-center",
              PINNED_FOOTER_CLASS,
              "max-sm:mx-0 max-sm:px-5",
            )}
          >
            <div className="text-muted-foreground flex min-w-0 flex-1 items-start gap-2 text-xs leading-relaxed">
              <History className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
              <span>{t("web.item.episodeOrder.footer")}</span>
            </div>
            {/* On a phone the status sits above the buttons, all on the end. */}
            <div className="flex shrink-0 flex-col items-end gap-2 sm:flex-row sm:items-center">
              {unplaced > 0 && (
                <span className="text-warning-label text-end text-xs font-medium">
                  {t("web.item.episodeOrder.unplacedShort", { count: unplaced })}
                </span>
              )}
              <div className="flex items-center gap-2">
                <Button variant="ghost" onClick={requestClose}>
                  {t("common.cancel")}
                </Button>
                <Button disabled={!changed || save.isPending} onClick={requestApply}>
                  {save.isPending && <Loader2 className="size-4 animate-spin" aria-hidden="true" />}
                  {t("web.item.episodeOrder.apply")}
                </Button>
              </div>
            </div>
          </div>
        )}

        <ConfirmDialog
          open={confirm !== null}
          onOpenChange={(next) => !next && setConfirm(null)}
          title={t("web.item.arrangeSeasons.discardTitle")}
          description={t(
            confirm?.kind === "close"
              ? arrangerEdited
                ? "web.item.arrangeSeasons.discardBody"
                : "web.item.episodeOrder.discardBody"
              : "web.item.arrangeSeasons.startOverBody",
          )}
          confirmLabel={t("web.item.arrangeSeasons.discard")}
          cancelLabel={t("web.item.arrangeSeasons.keepEditing")}
          variant="destructive"
          onConfirm={() => {
            const pending = confirm;
            setConfirm(null);
            if (pending?.kind === "close") onClose();
            else if (pending?.kind === "apply") apply();
            else if (pending?.kind === "startOver") startOver();
            else if (pending?.kind === "draft") {
              setArrangerEdited(false);
              setEdited(pending.next);
              setAutoFiles(pending.autoFiles);
            }
          }}
        />
      </DialogContent>
    </Dialog>
  );
}
