import { useState, useMemo, useCallback, useId, type ReactNode } from "react";
import { Lock, Unlock } from "lucide-react";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { MetadataTranslatePanel } from "@/components/MetadataTranslatePanel";
import { TagInput } from "@/components/TagInput";
import { CustomTagInput } from "@/components/CustomTagInput";
import ImageSelectorTab from "@/components/ImageSelectorTab";
import { FloatingSaveBar } from "@/components/FloatingSaveBar";
import type { ItemDetail } from "@/api/types";
import {
  useItemImageWritePending,
  useItemMetadataResetPending,
  useItemMetadataSavePending,
  useUpdateItemMetadata,
  useRefreshItemMetadata,
  type UpdateItemMetadataRequest,
} from "@/hooks/queries/items";
import { useEpisodeOrder } from "@/hooks/queries/episodeOrder";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useT, type MessageKey } from "@/i18n";
import { cn } from "@/lib/utils";
import {
  AIR_TIMEZONES,
  EXAMPLE_IMDB_ID,
  EXAMPLE_TIMEZONE,
  FIELD_LOCK_MAP,
  FIELD_NAME,
  FIELD_OVERVIEW,
  FIELD_RELEASE_DATES,
  FIELD_RUNTIME,
  initFormState,
  SECTIONS,
  type Section,
} from "./EditMetadataDialog.form";

// A season or episode row locks only what it stores and a refresh writes. Its
// artwork lock lives on the parent series, and its numbers can't lock.
const SEASON_FIELD_LOCK_MAP: Record<string, number> = {
  title: FIELD_NAME,
  overview: FIELD_OVERVIEW,
  air_date: FIELD_RELEASE_DATES,
};
const EPISODE_FIELD_LOCK_MAP: Record<string, number> = {
  ...SEASON_FIELD_LOCK_MAP,
  runtime: FIELD_RUNTIME,
};

const TYPE_LABEL_KEYS: Partial<Record<ItemDetail["type"], MessageKey>> = {
  movie: "web.item.editMetadata.typeMovie",
  series: "web.item.editMetadata.typeSeries",
  season: "web.item.editMetadata.typeSeason",
  episode: "web.item.editMetadata.typeEpisode",
  book: "web.search.typeBook",
  audiobook: "web.detail.hero.typeAudiobook",
  ebook: "web.detail.hero.typeEbook",
};

const RESET_DESCRIPTION_KEYS: Partial<Record<ItemDetail["type"], MessageKey>> = {
  series: "web.item.editMetadata.resetDescriptionSeries",
  season: "web.item.editMetadata.resetDescriptionSeason",
  episode: "web.item.editMetadata.resetDescriptionEpisode",
};

const FIELD_LOCK_MAPS: Partial<Record<ItemDetail["type"], Record<string, number>>> = {
  movie: FIELD_LOCK_MAP,
  series: FIELD_LOCK_MAP,
  book: FIELD_LOCK_MAP,
  audiobook: FIELD_LOCK_MAP,
  ebook: FIELD_LOCK_MAP,
  season: SEASON_FIELD_LOCK_MAP,
  episode: EPISODE_FIELD_LOCK_MAP,
};

interface EditMetadataDialogProps {
  libraryId?: number;
  item: ItemDetail;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** Renders the editor in place (Metadata Manager) instead of in a dialog. */
  inline?: boolean;
  /** Omits the outer card border and duplicate title header (when hosted inside ItemWorkspace). */
  flush?: boolean;
  /** Omits the Images section when artwork lives in the host's Artwork tab. */
  hideImages?: boolean;
  /** Opens this section; a new request object opens it again. */
  sectionRequest?: SectionRequest;
  /** Optional inline notice shown below the dialog header (e.g. stale refresh warning). */
  banner?: ReactNode;
}

/** Asks an inline editor to show a section, keeping its unsaved edits. */
export interface SectionRequest {
  section: Section;
}

/**
 * The same editor as EditMetadataDialog, laid out in the page. Saving or
 * discarding starts a fresh form from the item as it now is.
 */
export function EditMetadataPanel({
  item,
  sectionRequest,
  flush = false,
  hideImages = false,
}: {
  item: ItemDetail;
  sectionRequest?: SectionRequest;
  flush?: boolean;
  hideImages?: boolean;
}) {
  const [generation, setGeneration] = useState(0);
  return (
    <EditMetadataForm
      key={`${item.content_id}:${generation}`}
      item={item}
      open
      inline
      flush={flush}
      hideImages={hideImages}
      sectionRequest={sectionRequest}
      onOpenChange={() => setGeneration((g) => g + 1)}
    />
  );
}

// The item pages keep this dialog mounted while it is closed, and a page stays
// mounted when a link opens another title of the same kind ("More Like
// This"). The form is keyed by the item and by each opening, so every opening
// starts from the item as it is now: another title's values (#4212), the
// provider's after Reset to Provider, and none of the edits a closed dialog
// left unsaved (#4235). Closing keeps the form, so the dialog closes on what
// it showed, and an image applied while it is open updates it in place.
export default function EditMetadataDialog(props: EditMetadataDialogProps) {
  const [opening, setOpening] = useState({ open: props.open, count: 0 });
  if (props.open !== opening.open) {
    setOpening({ open: props.open, count: props.open ? opening.count + 1 : opening.count });
  }
  return <EditMetadataForm key={`${props.item.content_id}:${opening.count}`} {...props} />;
}

function EditMetadataForm({
  libraryId,
  item,
  open,
  onOpenChange,
  inline = false,
  flush = false,
  hideImages = false,
  sectionRequest,
  banner,
}: EditMetadataDialogProps) {
  const t = useT();
  const [activeSection, setActiveSection] = useState<Section>(sectionRequest?.section ?? "general");
  // A new request switches sections without a remount, which would drop edits.
  const [seenRequest, setSeenRequest] = useState(sectionRequest);
  if (sectionRequest !== seenRequest) {
    setSeenRequest(sectionRequest);
    if (sectionRequest) setActiveSection(sectionRequest.section);
  }
  // Keep only the fields this opening edited, like the locks below. The rest
  // show the item as it is now, so a refetch that lands while the dialog is
  // open, after a save or Reset to Provider, shows through instead of being
  // saved back over.
  const [edits, setEdits] = useState<Partial<ReturnType<typeof initFormState>>>({});
  // Keep only local changes to locks. Image selection updates the item while
  // this dialog is open, so a snapshot of the original locks can go stale.
  const [lockOverrides, setLockOverrides] = useState<Map<number, boolean>>(() => new Map());
  const [showResetConfirm, setShowResetConfirm] = useState(false);

  const updateMutation = useUpdateItemMetadata(item.content_id);
  // Each opening has a new form, so read a save, an image write, or a reset
  // from an earlier opening too.
  const savePending = useItemMetadataSavePending(item.content_id);
  const imageWritePending = useItemImageWritePending(item.content_id);
  const resetPending = useItemMetadataResetPending(item.content_id);
  const refreshMutation = useRefreshItemMetadata();
  // A save names the locks of the fields it edits and those that differ from the
  // item shown, and a reset clears them all, so either one waits for a running
  // write and the item it leaves.
  const writePending = savePending || imageWritePending || resetPending;

  // A season or episode has the series' content rating, which decides age limits.
  const ownsContentRating = item.type !== "season" && item.type !== "episode";
  // Seasons order by number, so a sort title would do nothing.
  const ownsSortTitle = item.type !== "season";
  const fieldLockMap = FIELD_LOCK_MAPS[item.type];
  // The server sends a movie's or series' custom tags only to a viewer who
  // curates its metadata. No provider writes them, so they have no lock.
  const hasCustomTags = item.custom_tags !== undefined;
  const isBook = item.type === "book" || item.type === "audiobook" || item.type === "ebook";
  // A book's fields mostly come from the tags of its files, which no provider
  // supplies, so a reset would empty them rather than restore them.
  const canResetToProvider = fieldLockMap !== undefined && !isBook;
  // One season or episode of a series with its own episode order can't be
  // reset alone; the server refuses it (reordered_series), so the button says
  // why up front and points to where the order is changed.
  const seriesId = item.type === "season" || item.type === "episode" ? (item.series_id ?? "") : "";
  const seriesOrder = useEpisodeOrder(seriesId, false, open && canResetToProvider);
  const resetRefused = seriesOrder.data?.inherited === false;
  const resetRefusedId = useId();
  const canEditImages = useIsActingAdmin() && !hideImages;
  const visibleSections = SECTIONS.filter(
    (s) => s.types.includes(item.type) && (s.key !== "images" || canEditImages),
  );
  const effectiveActiveSection = visibleSections.some((section) => section.key === activeSection)
    ? activeSection
    : "general";

  const originalForm = useMemo(() => initFormState(item), [item]);
  const form = useMemo(() => ({ ...originalForm, ...edits }), [originalForm, edits]);
  const lockedFields = useMemo(() => {
    const fields = new Set(item.locked_fields ?? []);
    for (const [field, locked] of lockOverrides) {
      if (locked) fields.add(field);
      else fields.delete(field);
    }
    return fields;
  }, [item.locked_fields, lockOverrides]);

  const setField = useCallback(
    (field: string, value: unknown) => {
      setEdits((prev) => ({ ...prev, [field]: value }));
      const lockField = fieldLockMap?.[field];
      if (lockField !== undefined) {
        setLockOverrides((prev) => new Map(prev).set(lockField, true));
      }
    },
    [fieldLockMap],
  );

  const toggleLock = useCallback(
    (metadataField: number) => {
      const locked = !lockedFields.has(metadataField);
      const stored = (item.locked_fields ?? []).includes(metadataField);
      const edited = Object.keys(edits).some((name) => fieldLockMap?.[name] === metadataField);
      setLockOverrides((prev) => {
        const next = new Map(prev);
        // A toggle put back is no change, or a save would undo the same lock
        // when another editor sets it meanwhile. An edited field keeps its lock.
        if (locked === stored && !(locked && edited)) next.delete(metadataField);
        else next.set(metadataField, locked);
        return next;
      });
    },
    [lockedFields, item.locked_fields, edits, fieldLockMap],
  );

  const lockedCount = lockedFields.size;

  // The fields and locks this opening changed, as the save would send them.
  function pendingChanges(): UpdateItemMetadataRequest {
    const data: UpdateItemMetadataRequest = {};

    if (form.title !== originalForm.title) data.title = form.title;
    if (form.sort_title !== originalForm.sort_title) data.sort_title = form.sort_title;
    if (form.original_title !== originalForm.original_title)
      data.original_title = form.original_title;
    if (form.overview !== originalForm.overview) data.overview = form.overview;
    if (form.tagline !== originalForm.tagline) data.tagline = form.tagline;
    if (form.content_rating !== originalForm.content_rating)
      data.content_rating = form.content_rating;
    if (form.year !== originalForm.year) data.year = form.year;
    if (form.runtime !== originalForm.runtime) data.runtime = form.runtime;
    if (JSON.stringify(form.genres) !== JSON.stringify(originalForm.genres))
      data.genres = form.genres;
    if (JSON.stringify(form.studios) !== JSON.stringify(originalForm.studios))
      data.studios = form.studios;
    if (JSON.stringify(form.networks) !== JSON.stringify(originalForm.networks))
      data.networks = form.networks;
    if (JSON.stringify(form.countries) !== JSON.stringify(originalForm.countries))
      data.countries = form.countries;
    if (JSON.stringify(form.custom_tags) !== JSON.stringify(originalForm.custom_tags))
      data.custom_tags = form.custom_tags;
    if (form.release_date !== originalForm.release_date)
      data.release_date = form.release_date || null;
    if (form.first_air_date !== originalForm.first_air_date)
      data.first_air_date = form.first_air_date || null;
    if (form.last_air_date !== originalForm.last_air_date)
      data.last_air_date = form.last_air_date || null;
    if (form.air_time !== originalForm.air_time) data.air_time = form.air_time || null;
    if (form.air_timezone !== originalForm.air_timezone)
      data.air_timezone = form.air_timezone || null;
    if (form.air_date !== originalForm.air_date) data.air_date = form.air_date || null;
    if (form.rating_imdb !== originalForm.rating_imdb) data.rating_imdb = form.rating_imdb;
    if (form.rating_tmdb !== originalForm.rating_tmdb) data.rating_tmdb = form.rating_tmdb;
    if (form.rating_rt_critic !== originalForm.rating_rt_critic)
      data.rating_rt_critic = form.rating_rt_critic;
    if (form.rating_rt_audience !== originalForm.rating_rt_audience)
      data.rating_rt_audience = form.rating_rt_audience;
    if (form.imdb_id !== originalForm.imdb_id) data.imdb_id = form.imdb_id;
    if (form.tmdb_id !== originalForm.tmdb_id) data.tmdb_id = form.tmdb_id;
    if (form.tvdb_id !== originalForm.tvdb_id) data.tvdb_id = form.tvdb_id;
    if (form.season_number !== originalForm.season_number) data.season_number = form.season_number;
    if (form.episode_number !== originalForm.episode_number)
      data.episode_number = form.episode_number;

    if (fieldLockMap) {
      // Only the locks changed here, so one another editor set stays. An edited
      // field shown locked always sends its lock: another editor may have removed
      // it since, and the new value must not be saved unlocked.
      const stored = item.locked_fields ?? [];
      const edited = Object.keys(data).map((name) => fieldLockMap[name]);
      const added = [...lockedFields].filter(
        (field) => !stored.includes(field) || edited.includes(field),
      );
      const removed = stored.filter((field) => !lockedFields.has(field));
      if (added.length > 0) data.lock_fields = added;
      if (removed.length > 0) data.unlock_fields = removed;
    }
    return data;
  }

  const hasChanges = Object.keys(pendingChanges()).length > 0;
  // The dialog's Cancel is its own guard; an inline editor reports its edits so
  // leaving the page asks first.
  useReportUnsavedChanges(inline && hasChanges);

  function handleSave() {
    const data = pendingChanges();
    if (Object.keys(data).length === 0) {
      onOpenChange(false);
      return;
    }

    updateMutation.mutate(data, {
      onSuccess: () => onOpenChange(false),
    });
  }

  function handleReset() {
    setShowResetConfirm(false);
    // The server clears the locks in the reset's own write, so a reset that
    // fails keeps them.
    onOpenChange(false);
    refreshMutation.mutate({
      item: libraryId === undefined ? item : { ...item, library_id: libraryId },
      mode: "reset",
    });
  }

  // A field row passes its label, so a screen reader names the toggle after
  // its field and reads whether it is locked from aria-pressed.
  function renderLockIcon(fieldName: string) {
    const metadataField = fieldLockMap?.[fieldName];
    if (metadataField === undefined) return undefined;
    const isLocked = lockedFields.has(metadataField);
    return (label: string) => (
      <button
        type="button"
        onClick={() => toggleLock(metadataField)}
        aria-label={t("web.item.editMetadata.lockField", { field: label })}
        aria-pressed={isLocked}
        className={cn(
          "inline-flex items-center gap-1 text-[0.625rem] transition-colors",
          // A 24px target (WCAG 2.5.8) whose padding keeps the focus ring off the
          // icon and label. The negative margins keep the label row's height and
          // the icon flush with the field's end edge. On touch, the hit area grows
          // to 44px wide and into the space above, but never down into the field.
          "focus-visible:ring-ring/50 relative -my-[3px] -me-1.5 min-h-6 min-w-6 justify-center rounded-md px-1.5 outline-none focus-visible:ring-[3px]",
          "pointer-coarse:after:absolute pointer-coarse:after:-start-4 pointer-coarse:after:-end-1 pointer-coarse:after:-top-2.5 pointer-coarse:after:bottom-0",
          // Unlocked keeps 3:1 on the dialog surface (the icon is the only visible
          // sign it's a control) and stays quieter than locked amber, also in high
          // contrast mode, which brightens the muted colour.
          isLocked
            ? "text-amber-800 hover:text-amber-900 dark:text-amber-300 dark:hover:text-amber-200"
            : "text-muted-foreground/70 hover:text-muted-foreground",
        )}
        title={
          isLocked
            ? t("web.item.editMetadata.lockedTitle")
            : t("web.item.editMetadata.unlockedTitle")
        }
      >
        {isLocked ? <Lock className="size-3" /> : <Unlock className="size-3" />}
        {isLocked ? t("web.item.editMetadata.locked") : ""}
      </button>
    );
  }

  const typeLabel = t(TYPE_LABEL_KEYS[item.type] ?? "web.item.editMetadata.typeEpisode");
  // From sm up the section list is a column with room at its foot for Reset;
  // on a phone it is a row of tabs, so Reset stays in the footer.
  const resetInList = useMediaQuery("(min-width: 640px)");
  const resetControls = canResetToProvider && (
    <>
      <Button
        variant="ghost"
        size="sm"
        onClick={() => setShowResetConfirm(true)}
        disabled={writePending || resetRefused}
        aria-describedby={resetRefused ? resetRefusedId : undefined}
        className="text-muted-foreground hover:text-foreground"
      >
        {t("web.item.editMetadata.resetToProvider")}
      </Button>
      {resetRefused && (
        <p id={resetRefusedId} className="text-muted-foreground px-3 text-xs leading-snug">
          {t("web.item.editMetadata.resetReorderedSeries", {
            reset: t("web.item.editMetadata.resetToProvider"),
            manage: t("web.detail.actions.manage"),
            episode_order: t("web.detail.actions.episodeOrder"),
          })}
        </p>
      )}
    </>
  );
  const Header = inline ? "div" : DialogHeader;
  const Title = inline ? "h3" : DialogTitle;
  const Frame = flush ? FlushFrame : inline ? InlineFrame : DialogFrame;

  return (
    <>
      <Frame open={open} onOpenChange={onOpenChange}>
        {/* Header — omitted when hosted flush under ItemWorkspace's hero */}
        {/* The chip and lock count wrap to their own lines on a narrow phone, so
              the title keeps its whole words instead of breaking mid-word. */}
        {!flush && (
          <Header
            className={cn(
              "border-border/10 flex shrink-0 flex-row flex-wrap items-center justify-between gap-x-4 gap-y-1.5 border-b px-5 py-4",
              !inline && "pe-12",
            )}
          >
            <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1.5">
              <Title className="text-[0.9375rem] font-semibold">
                {inline ? item.title : t("web.item.dialog.editMetadataTitle")}
              </Title>
              <span className="bg-muted/50 text-muted-foreground rounded px-2 py-0.5 text-[0.6875rem]">
                {typeLabel}
              </span>
            </div>
            {fieldLockMap && lockedCount > 0 && (
              <span className="text-muted-foreground flex items-center gap-1 text-[0.6875rem]">
                <Lock className="size-3" />
                {t("web.item.editMetadata.lockedCount", { count: lockedCount })}
              </span>
            )}
          </Header>
        )}

        {banner ? <div className="shrink-0 px-5 pt-3">{banner}</div> : null}

        {/* The dialog keeps one height for every section, so its section list
            and buttons stay put. A flex-1 basis would override that height and
            size it to each section's content. */}
        <div
          className={cn(
            "flex min-h-0 flex-col",
            flush ? "flex-1 @2xl/editor:flex-row" : inline ? "flex-1 sm:flex-row" : "sm:flex-row",
          )}
          style={inline ? (flush ? undefined : { minHeight: 480 }) : { height: "min(70vh, 580px)" }}
        >
          {/* Sidebar — horizontal tabs on narrow containers, vertical when wide enough */}
          <nav
            className={cn(
              "flex flex-shrink-0 overflow-x-auto border-b",
              flush
                ? "border-border/60 bg-muted/20 gap-0.5 px-2 @2xl/editor:w-48 @2xl/editor:flex-col @2xl/editor:overflow-y-auto @2xl/editor:border-e @2xl/editor:border-b-0 @2xl/editor:px-2.5 @2xl/editor:py-3"
                : "border-border/10 bg-black/10 sm:w-[160px] sm:flex-col sm:overflow-y-auto sm:border-e sm:border-b-0 sm:py-2",
            )}
          >
            {visibleSections.map((section) => (
              <button
                key={section.key}
                type="button"
                onClick={() => setActiveSection(section.key)}
                className={cn(
                  "text-start text-[0.8125rem] font-medium whitespace-nowrap transition-colors",
                  flush
                    ? cn(
                        "px-3 py-2 @2xl/editor:rounded-md @2xl/editor:py-1.5 @2xl/editor:break-words @2xl/editor:whitespace-normal @2xl/editor:focus-visible:-outline-offset-2!",
                        effectiveActiveSection === section.key
                          ? "border-primary text-foreground @2xl/editor:bg-secondary border-b-2 @2xl/editor:border-b-0 @2xl/editor:font-semibold"
                          : "text-muted-foreground hover:text-foreground @2xl/editor:hover:bg-accent/60",
                      )
                    : cn(
                        "px-4 py-2 sm:break-words sm:whitespace-normal sm:focus-visible:-outline-offset-2!",
                        effectiveActiveSection === section.key
                          ? "border-primary bg-primary/8 text-primary max-sm:border-b-2 sm:border-e-2"
                          : "text-muted-foreground hover:text-foreground",
                      ),
                )}
              >
                {t(section.label)}
              </button>
            ))}
            {/* Reset sits at the foot of the vertical section list when wide enough;
                in narrow layouts it sits in the footer below the form. */}
            {flush
              ? resetControls && (
                  <div className="border-border/60 mt-auto hidden flex-col items-start gap-1 border-t px-1 pt-3 pb-1 @2xl/editor:flex">
                    {resetControls}
                  </div>
                )
              : resetInList &&
                resetControls && (
                  <div className="mt-auto flex flex-col items-center gap-1 px-2 pt-4 pb-2 text-center">
                    {resetControls}
                  </div>
                )}
          </nav>

          {/* Content */}
          <div className="min-h-0 min-w-0 flex-1 overflow-y-auto px-4 py-4 sm:px-6 sm:py-5">
            <div className={cn(flush && "max-w-3xl")}>
              {/* Fields stay read-only while a save runs: the save sends what was
                  there when it started, and the fresh form it ends with would drop
                  anything typed meanwhile. */}
              <fieldset disabled={savePending} className="contents">
                {effectiveActiveSection === "general" && (
                  <div className="space-y-4">
                    <FieldRow
                      label={t("web.item.dialog.fieldTitle")}
                      lockIcon={renderLockIcon("title")}
                    >
                      {(id) => (
                        <Input
                          id={id}
                          value={form.title}
                          onChange={(e) => setField("title", e.target.value)}
                        />
                      )}
                    </FieldRow>

                    <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                      {ownsSortTitle && (
                        <FieldRow
                          label={t("web.item.editMetadata.sortTitle")}
                          lockIcon={renderLockIcon("sort_title")}
                        >
                          {(id) => (
                            <Input
                              id={id}
                              value={form.sort_title}
                              onChange={(e) => setField("sort_title", e.target.value)}
                            />
                          )}
                        </FieldRow>
                      )}
                      <FieldRow
                        label={t("web.item.editMetadata.originalTitle")}
                        lockIcon={renderLockIcon("original_title")}
                      >
                        {(id) => (
                          <Input
                            id={id}
                            value={form.original_title}
                            onChange={(e) => setField("original_title", e.target.value)}
                          />
                        )}
                      </FieldRow>
                    </div>

                    <FieldRow
                      label={t("web.item.editMetadata.overview")}
                      lockIcon={renderLockIcon("overview")}
                    >
                      {(id) => (
                        <Textarea
                          id={id}
                          value={form.overview}
                          onChange={(e) => setField("overview", e.target.value)}
                          rows={4}
                          className="resize-y"
                        />
                      )}
                    </FieldRow>

                    <FieldRow
                      label={t("web.item.editMetadata.tagline")}
                      lockIcon={renderLockIcon("tagline")}
                    >
                      {(id) => (
                        <Input
                          id={id}
                          value={form.tagline}
                          onChange={(e) => setField("tagline", e.target.value)}
                          placeholder={t("web.item.editMetadata.noTagline")}
                        />
                      )}
                    </FieldRow>

                    {["movie", "series", "season", "episode"].includes(item.type) && (
                      <MetadataTranslatePanel item={item} />
                    )}

                    <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                      {ownsContentRating && (
                        <FieldRow
                          label={t("web.item.editMetadata.contentRating")}
                          lockIcon={renderLockIcon("content_rating")}
                        >
                          {(id) => (
                            <Input
                              id={id}
                              value={form.content_rating}
                              onChange={(e) => setField("content_rating", e.target.value)}
                            />
                          )}
                        </FieldRow>
                      )}

                      {item.type === "movie" && (
                        <FieldRow
                          label={t("web.item.editMetadata.runtime")}
                          lockIcon={renderLockIcon("runtime")}
                        >
                          {(id) => (
                            <Input
                              id={id}
                              type="number"
                              value={form.runtime || ""}
                              onChange={(e) => setField("runtime", parseInt(e.target.value) || 0)}
                            />
                          )}
                        </FieldRow>
                      )}

                      {item.type === "season" && (
                        <FieldRow label={t("web.item.editMetadata.seasonNumber")}>
                          {(id) => (
                            <Input
                              id={id}
                              type="number"
                              value={form.season_number ?? ""}
                              onChange={(e) =>
                                setField("season_number", parseInt(e.target.value) || undefined)
                              }
                            />
                          )}
                        </FieldRow>
                      )}

                      {item.type === "episode" && (
                        <FieldRow label={t("web.item.editMetadata.seasonNumber")}>
                          {(id) => (
                            <Input
                              id={id}
                              type="number"
                              value={form.season_number ?? ""}
                              disabled
                              className="opacity-50"
                            />
                          )}
                        </FieldRow>
                      )}
                    </div>

                    {item.type === "episode" && (
                      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                        <FieldRow label={t("web.item.editMetadata.episodeNumber")}>
                          {(id) => (
                            <Input
                              id={id}
                              type="number"
                              value={form.episode_number ?? ""}
                              onChange={(e) =>
                                setField("episode_number", parseInt(e.target.value) || undefined)
                              }
                            />
                          )}
                        </FieldRow>
                        <FieldRow
                          label={t("web.item.editMetadata.runtime")}
                          lockIcon={renderLockIcon("runtime")}
                        >
                          {(id) => (
                            <Input
                              id={id}
                              type="number"
                              value={form.runtime || ""}
                              onChange={(e) => setField("runtime", parseInt(e.target.value) || 0)}
                            />
                          )}
                        </FieldRow>
                      </div>
                    )}
                  </div>
                )}

                {effectiveActiveSection === "dates" && (
                  <div className="space-y-4">
                    {(item.type === "movie" || item.type === "series" || isBook) && (
                      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                        <FieldRow
                          label={t("web.item.dialog.fieldYear")}
                          lockIcon={renderLockIcon("year")}
                        >
                          {(id) => (
                            <Input
                              id={id}
                              type="number"
                              value={form.year || ""}
                              onChange={(e) => setField("year", parseInt(e.target.value) || 0)}
                            />
                          )}
                        </FieldRow>

                        {(item.type === "movie" || isBook) && (
                          <FieldRow
                            label={t("web.item.editMetadata.releaseDate")}
                            lockIcon={renderLockIcon("release_date")}
                          >
                            {(id) => (
                              <Input
                                id={id}
                                type="date"
                                value={form.release_date}
                                onChange={(e) => setField("release_date", e.target.value)}
                              />
                            )}
                          </FieldRow>
                        )}

                        {item.type === "series" && (
                          <FieldRow
                            label={t("web.item.editMetadata.firstAirDate")}
                            lockIcon={renderLockIcon("first_air_date")}
                          >
                            {(id) => (
                              <Input
                                id={id}
                                type="date"
                                value={form.first_air_date}
                                onChange={(e) => setField("first_air_date", e.target.value)}
                              />
                            )}
                          </FieldRow>
                        )}
                      </div>
                    )}

                    {item.type === "series" && (
                      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 md:grid-cols-3">
                        <FieldRow
                          label={t("web.item.editMetadata.lastAirDate")}
                          lockIcon={renderLockIcon("last_air_date")}
                        >
                          {(id) => (
                            <Input
                              id={id}
                              type="date"
                              value={form.last_air_date}
                              onChange={(e) => setField("last_air_date", e.target.value)}
                            />
                          )}
                        </FieldRow>
                        <FieldRow
                          label={t("web.item.editMetadata.airTime")}
                          lockIcon={renderLockIcon("air_time")}
                        >
                          {(id) => (
                            <Input
                              id={id}
                              type="time"
                              value={form.air_time}
                              onChange={(e) => setField("air_time", e.target.value)}
                            />
                          )}
                        </FieldRow>
                        <FieldRow
                          label={t("web.item.editMetadata.airTimezone")}
                          lockIcon={renderLockIcon("air_timezone")}
                        >
                          {(id) => (
                            <>
                              <Input
                                id={id}
                                list="air-timezone-options"
                                value={form.air_timezone}
                                placeholder={EXAMPLE_TIMEZONE}
                                onChange={(e) => setField("air_timezone", e.target.value)}
                              />
                              <datalist id="air-timezone-options">
                                {AIR_TIMEZONES.map((timezone) => (
                                  <option key={timezone} value={timezone} />
                                ))}
                              </datalist>
                            </>
                          )}
                        </FieldRow>
                      </div>
                    )}

                    {(item.type === "season" || item.type === "episode") && (
                      <FieldRow
                        label={t("web.item.editMetadata.airDate")}
                        lockIcon={renderLockIcon("air_date")}
                      >
                        {(id) => (
                          <Input
                            id={id}
                            type="date"
                            value={form.air_date}
                            onChange={(e) => setField("air_date", e.target.value)}
                          />
                        )}
                      </FieldRow>
                    )}

                    {(item.type === "movie" || item.type === "series") && (
                      <>
                        <div className="text-muted-foreground pt-2 text-[0.6875rem] font-semibold tracking-wider uppercase">
                          {t("web.item.editMetadata.ratings")}
                        </div>
                        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                          <FieldRow
                            label={t("web.item.editMetadata.imdbRating")}
                            lockIcon={renderLockIcon("rating_imdb")}
                          >
                            {(id) => (
                              <Input
                                id={id}
                                type="number"
                                step="0.1"
                                min="0"
                                max="10"
                                value={form.rating_imdb ?? ""}
                                onChange={(e) =>
                                  setField(
                                    "rating_imdb",
                                    e.target.value ? parseFloat(e.target.value) : null,
                                  )
                                }
                              />
                            )}
                          </FieldRow>
                          <FieldRow
                            label={t("web.item.editMetadata.tmdbRating")}
                            lockIcon={renderLockIcon("rating_tmdb")}
                          >
                            {(id) => (
                              <Input
                                id={id}
                                type="number"
                                step="0.1"
                                min="0"
                                max="10"
                                value={form.rating_tmdb ?? ""}
                                onChange={(e) =>
                                  setField(
                                    "rating_tmdb",
                                    e.target.value ? parseFloat(e.target.value) : null,
                                  )
                                }
                              />
                            )}
                          </FieldRow>
                          <FieldRow
                            label={t("web.item.editMetadata.rtCritic")}
                            lockIcon={renderLockIcon("rating_rt_critic")}
                          >
                            {(id) => (
                              <Input
                                id={id}
                                type="number"
                                min="0"
                                max="100"
                                value={form.rating_rt_critic ?? ""}
                                onChange={(e) =>
                                  setField(
                                    "rating_rt_critic",
                                    e.target.value ? parseInt(e.target.value) : null,
                                  )
                                }
                              />
                            )}
                          </FieldRow>
                          <FieldRow
                            label={t("web.item.editMetadata.rtAudience")}
                            lockIcon={renderLockIcon("rating_rt_audience")}
                          >
                            {(id) => (
                              <Input
                                id={id}
                                type="number"
                                min="0"
                                max="100"
                                value={form.rating_rt_audience ?? ""}
                                onChange={(e) =>
                                  setField(
                                    "rating_rt_audience",
                                    e.target.value ? parseInt(e.target.value) : null,
                                  )
                                }
                              />
                            )}
                          </FieldRow>
                        </div>
                      </>
                    )}
                  </div>
                )}

                {effectiveActiveSection === "tags" && (
                  <div className="space-y-4">
                    <FieldRow
                      label={t("web.item.editMetadata.genres")}
                      lockIcon={renderLockIcon("genres")}
                    >
                      {(id) => (
                        <TagInput
                          id={id}
                          value={form.genres}
                          onChange={(v) => setField("genres", v)}
                          placeholder={t("web.item.editMetadata.addGenre")}
                        />
                      )}
                    </FieldRow>

                    <FieldRow
                      label={t("web.item.editMetadata.studios")}
                      lockIcon={renderLockIcon("studios")}
                    >
                      {(id) => (
                        <TagInput
                          id={id}
                          value={form.studios}
                          onChange={(v) => setField("studios", v)}
                          placeholder={t("web.item.editMetadata.addStudio")}
                        />
                      )}
                    </FieldRow>

                    {item.type === "series" && (
                      <FieldRow
                        label={t("web.item.editMetadata.networks")}
                        lockIcon={renderLockIcon("networks")}
                      >
                        {(id) => (
                          <TagInput
                            id={id}
                            value={form.networks}
                            onChange={(v) => setField("networks", v)}
                            placeholder={t("web.item.editMetadata.addNetwork")}
                          />
                        )}
                      </FieldRow>
                    )}

                    <FieldRow
                      label={t("web.item.editMetadata.countries")}
                      lockIcon={renderLockIcon("countries")}
                    >
                      {(id) => (
                        <TagInput
                          id={id}
                          value={form.countries}
                          onChange={(v) => setField("countries", v)}
                          placeholder={t("web.item.editMetadata.addCountry")}
                        />
                      )}
                    </FieldRow>

                    {hasCustomTags && (
                      <FieldRow
                        label={t("web.item.editMetadata.customTags")}
                        hint={t("web.item.editMetadata.customTagsHint")}
                      >
                        {(id) => (
                          <CustomTagInput
                            id={id}
                            value={form.custom_tags}
                            onChange={(v) => setField("custom_tags", v)}
                          />
                        )}
                      </FieldRow>
                    )}
                  </div>
                )}

                {effectiveActiveSection === "ids" && (
                  <div className="space-y-4">
                    <FieldRow label={t("web.item.dialog.imdbId")}>
                      {(id) => (
                        <Input
                          id={id}
                          value={form.imdb_id}
                          onChange={(e) => setField("imdb_id", e.target.value)}
                          placeholder={EXAMPLE_IMDB_ID}
                        />
                      )}
                    </FieldRow>
                    <FieldRow label={t("web.item.dialog.tmdbId")}>
                      {(id) => (
                        <Input
                          id={id}
                          value={form.tmdb_id}
                          onChange={(e) => setField("tmdb_id", e.target.value)}
                        />
                      )}
                    </FieldRow>
                    <FieldRow label={t("web.item.dialog.tvdbId")}>
                      {(id) => (
                        <Input
                          id={id}
                          value={form.tvdb_id}
                          onChange={(e) => setField("tvdb_id", e.target.value)}
                        />
                      )}
                    </FieldRow>
                  </div>
                )}

                {canEditImages && (
                  <div
                    className={
                      effectiveActiveSection === "images" ? "flex h-full flex-col" : "hidden"
                    }
                  >
                    <ImageSelectorTab
                      item={item}
                      enabled={effectiveActiveSection === "images"}
                      inline={inline}
                    />
                  </div>
                )}
              </fieldset>
            </div>
          </div>
        </div>

        {/* Footer */}
        <div
          className={cn(
            "border-border/10 flex shrink-0 flex-col-reverse gap-2 border-t px-4 py-3 sm:flex-row sm:items-center sm:justify-end sm:px-5 sm:py-3.5",
            // When wide enough, Reset sits in the section list, so the footer holds
            // only the dialog's Cancel and Save; inline panels hide it there.
            flush
              ? !resetControls
                ? "hidden"
                : "@2xl/editor:hidden"
              : inline && (resetInList || !resetControls) && "hidden",
          )}
        >
          {(flush || !resetInList) && (
            <div className="flex min-w-0 flex-col items-start gap-1">{resetControls}</div>
          )}
          {inline ? (
            hasChanges && (
              <FloatingSaveBar
                title={item.title}
                saving={savePending}
                disabled={writePending}
                onDiscard={() => onOpenChange(false)}
                onSave={handleSave}
              />
            )
          ) : (
            <div className="flex gap-2 max-sm:w-full">
              <Button
                variant="outline"
                size="sm"
                onClick={() => onOpenChange(false)}
                className="max-sm:flex-1"
              >
                {t("common.cancel")}
              </Button>
              <Button
                size="sm"
                onClick={handleSave}
                disabled={writePending}
                className="max-sm:flex-1"
              >
                {savePending ? t("web.item.dialog.saving") : t("web.item.editMetadata.saveChanges")}
              </Button>
            </div>
          )}
        </div>
      </Frame>

      <ConfirmDialog
        open={showResetConfirm}
        onOpenChange={setShowResetConfirm}
        title={t("web.item.editMetadata.resetToProvider")}
        description={t(
          RESET_DESCRIPTION_KEYS[item.type] ?? "web.item.editMetadata.resetDescription",
        )}
        confirmLabel={t("web.item.editMetadata.resetConfirm")}
        variant="destructive"
        onConfirm={handleReset}
      />
    </>
  );
}

// The row gives its control an id, so the label names the control and
// clicking the label focuses it.
function FieldRow({
  label,
  hint,
  lockIcon,
  children,
}: {
  label: string;
  hint?: string;
  lockIcon?: (label: string) => React.ReactNode;
  children: (id: string) => React.ReactNode;
}) {
  const id = useId();
  return (
    <div>
      <div className="mb-1.5 flex items-center justify-between">
        <Label htmlFor={id} className="text-muted-foreground text-[0.75rem] font-medium">
          {label}
        </Label>
        {lockIcon?.(label)}
      </div>
      {children(id)}
      {hint && <p className="text-muted-foreground mt-1.5 text-xs">{hint}</p>}
    </div>
  );
}

type FrameProps = {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  children: React.ReactNode;
};

function DialogFrame({ open, onOpenChange, children }: FrameProps) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        className="flex max-w-5xl flex-col gap-0 overflow-hidden p-0 sm:max-w-5xl"
        showCloseButton
      >
        {children}
      </DialogContent>
    </Dialog>
  );
}

function InlineFrame({ children }: FrameProps) {
  return (
    <section className="bg-card border-border/60 flex flex-col overflow-hidden rounded-xl border">
      {children}
    </section>
  );
}

function FlushFrame({ children }: FrameProps) {
  return <div className="@container/editor flex min-h-0 flex-1 flex-col">{children}</div>;
}
