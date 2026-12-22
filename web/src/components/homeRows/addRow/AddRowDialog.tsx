import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Plus, Search, Trash2 } from "lucide-react";
import { Link } from "react-router";
import { toast } from "sonner";
import { StepCount, StepDialog } from "@/components/calm/StepDialog";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useRowPreview } from "@/hooks/queries/homeRows/useRowPreview";
import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useAppLanguage, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import {
  isPersonalRowKind,
  pickerGroups,
  rowKindLabel,
  rowKindSentence,
  type PickerCard,
} from "@/lib/homeRows/catalog";
import { canCopyToLibraries, copyTargetPages, libraryCopyIds } from "@/lib/homeRows/bulkCopy";
import { pageLabel as labelOfPage, libraryPagesOf } from "@/lib/homeRows/pages";
import { collectionIdOf } from "@/lib/homeRows/payloads";
import { holdsCollections } from "@/lib/sectionTypes";
import {
  LIBRARY_CHOICE_PROBLEM_TEXT,
  leadsNextUp,
  libraryChoiceProblem,
  settleLibraryChoice,
} from "@/lib/homeRows/libraryChoice";
import {
  canSaveDraft,
  DRAFT_FIELD_LABELS,
  draftForPreset,
  draftFromRow,
  findRecipe,
  mergeReloadedDraft,
  previewWaitText,
  savedTitle,
  withVariant,
  type DraftField,
  type RowDraft,
} from "@/lib/homeRows/rowDraft";
import { searchPickerGroups } from "@/lib/homeRows/search";
import {
  RowChangedError,
  type EditSession,
  type HomeRowsAdapter,
  type RowCollections,
} from "@/lib/homeRows/types";
import { rowOrigin } from "@/lib/homeRows/rowOrigin";
import { showsLabel, variantLocked } from "@/lib/homeRows/variants";
import type { RecipeCatalogResponse } from "@/lib/recipes";
import { cn } from "@/lib/utils";
import type { ParamLibrary } from "./ParamFields";
import { LockNote } from "../notes";
import { RowForm, type CollectionChoices } from "./RowForm";
import { RowPicker } from "./RowPicker";

export interface AddRowDialogProps {
  adapter: HomeRowsAdapter;
  catalog: RecipeCatalogResponse | undefined;
  catalogFailed?: boolean;
  libraries: ParamLibrary[];
  /** Edit row when set, Add row otherwise. */
  session: EditSession | null;
  /** Add row opened from a link on a draft: starts at step 2 with it. */
  initialSeed?: {
    draft: RowDraft;
    /** Replaces step 2's back link to the picker. */
    back?: { label: string; onClick: () => void };
  };
  onClose: () => void;
  /** After a row is added or saved, with the ids of new rows. */
  onSaved: (newIds: string[]) => void;
  onDelete?: (session: EditSession) => void;
  /** Settings > Home Screen: the server locks a row of its own once this profile changes it. */
  locksRows?: boolean;
  /** The footer's delete button, when "Delete row…" isn't what it does. */
  deleteLabel?: string;
}

const NO_COLLECTIONS: RowCollections = { options: [], loading: false, failed: false, href: "" };

function sentenceWithoutStop(sentence: string) {
  return sentence.replace(/\.$/, "");
}

function errorMessage(error: unknown, fallback: string) {
  return error instanceof Error && error.message ? error.message : fallback;
}

/**
 * Add row (step 1: pick a kind; step 2: preview, variant, name, More
 * options) and Edit row (step 2 with Shows · Change and Delete row…) in one
 * dialog. Below 1024px it is a bottom sheet, and step 2 is full height.
 */
export function AddRowDialog({
  adapter,
  catalog,
  catalogFailed,
  libraries,
  session: initialSession,
  initialSeed,
  onClose,
  onSaved,
  onDelete,
  locksRows = false,
  deleteLabel,
}: AddRowDialogProps) {
  const t = useT();
  const editing = initialSession !== null;
  const narrow = useMediaQuery("(max-width: 1023px)");
  const phone = useMediaQuery("(max-width: 639px)");
  const page = labelOfPage(adapter.page, adapter.pages);
  const [step, setStep] = useState<"pick" | "form">(editing || initialSeed ? "form" : "pick");
  const [query, setQuery] = useState("");
  const [session, setSession] = useState(initialSession);
  const [original, setOriginal] = useState<RowDraft | null>(() =>
    initialSession ? draftFromRow(initialSession.row, catalog) : null,
  );
  const [draft, setDraft] = useState<RowDraft | null>(original ?? initialSeed?.draft ?? null);
  // A row opened before the kinds of rows loaded couldn't tell whether its name
  // is still its variant's preset name; work that out once they arrive.
  const [namedWithCatalog, setNamedWithCatalog] = useState(catalog !== undefined);
  if (catalog && !namedWithCatalog) {
    setNamedWithCatalog(true);
    if (session && original && draft) {
      const settled = draftFromRow(session.row, catalog);
      setOriginal(settled);
      if (draft.title === original.title) {
        setDraft({ ...draft, titleFollowsVariant: settled.titleFollowsVariant });
      }
    }
  }
  const [conflict, setConflict] = useState(false);
  const [changedUpstream, setChangedUpstream] = useState<DraftField[]>([]);
  const [busy, setBusy] = useState(false);
  const busyRef = useRef(false);
  const mounted = useRef(true);
  const searchRef = useRef<HTMLInputElement>(null);
  const headingRef = useRef<HTMLHeadingElement>(null);
  const firstStep = useRef(true);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  // Moving between steps puts focus where the new step starts.
  useEffect(() => {
    if (firstStep.current) {
      firstStep.current = false;
      return;
    }
    if (step === "pick") searchRef.current?.focus();
    else headingRef.current?.focus();
  }, [step]);

  // The groups' names and cards come from plain helpers; rebuild them on a language change.
  const language = useAppLanguage();
  const groups = useMemo(
    () => searchPickerGroups(pickerGroups(catalog), query),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- language: the groups' language
    [catalog, query, language],
  );
  const typesOnPage = useMemo(
    () => new Set(adapter.rows.map((row) => row.sectionType)),
    [adapter.rows],
  );
  const collections = adapter.collections ?? NO_COLLECTIONS;
  const collectionChoices = useMemo<CollectionChoices>(() => {
    const value =
      draft?.sectionType === "collection" ? collectionIdOf(draft.config, adapter.surface) : "";
    return {
      collections,
      pageLabel: page,
      onPageIds: new Set(
        adapter.rows
          .filter((row) => row.sectionType === "collection")
          .map((row) => collectionIdOf(row.config, adapter.surface)),
      ),
      value,
      current: collections.options.find((option) => option.id === value),
    };
  }, [collections, page, adapter.rows, adapter.surface, draft]);
  const rowLibraries =
    draft && !holdsCollections(draft.sectionType) ? adapter.rowLibraries : undefined;
  // A library choice changed back to the opened row's keeps that row's stored keys.
  const storedConfig =
    original && draft && original.sectionType === draft.sectionType ? original.config : {};
  const libraryProblem =
    draft && rowLibraries
      ? libraryChoiceProblem(
          draft.config,
          rowLibraries.libraries,
          rowLibraries.homeExcluded,
          storedConfig,
        )
      : null;
  // What a save or preview sends: the draft with its library choice finished.
  const settled = draft && {
    ...draft,
    config: settleLibraryChoice(draft.config, storedConfig),
  };
  const previewWait =
    (draft ? previewWaitText(draft, adapter.surface) : null) ??
    (libraryProblem && t(LIBRARY_CHOICE_PROBLEM_TEXT[libraryProblem]));
  // Why the strip shows no titles: this surface has no preview, or the draft can't have one yet.
  let previewOffText = t("web.home.addRow.previewUnavailable");
  if (adapter.surface === "profile")
    previewOffText = editing
      ? t("web.home.addRow.previewAfterSave", { page })
      : t("web.home.addRow.previewAfterAdd", { page });
  else if (adapter.capabilities.draftPreview && previewWait) previewOffText = previewWait;
  const libraryPages = useMemo(() => libraryPagesOf(adapter.pages), [adapter.pages]);
  // A new row on a library page may go to other library pages too, when its
  // settings can be copied as they are, but only to pages it fits.
  const targetPages =
    !editing &&
    adapter.capabilities.libraryCopies &&
    adapter.page.kind === "library" &&
    draft !== null &&
    canCopyToLibraries(draft)
      ? copyTargetPages(draft, libraryPages, adapter.page.libraryId)
      : [];
  const copyPages =
    adapter.page.kind === "library" && targetPages.length > 1
      ? { pages: targetPages, currentId: adapter.page.libraryId }
      : undefined;
  const copies = copyPages && draft ? libraryCopyIds(draft, adapter.page, libraryPages) : [];
  const preview = useRowPreview(
    settled ?? { sectionType: "", config: {} },
    adapter.page,
    adapter.capabilities.draftPreview && step === "form" && draft !== null && !previewWait,
  );

  const def = draft ? findRecipe(catalog, draft.sectionType) : undefined;
  const locked = draft ? variantLocked(draft.sectionType, draft.config) : false;
  const canSave = draft !== null && canSaveDraft(draft, adapter.surface) && !libraryProblem;

  function pick(card: PickerCard, presetKey?: string) {
    const preset = card.def.presets.find((entry) => entry.key === presetKey) ?? card.def.presets[0];
    const fresh = draftForPreset(card.def, preset);
    setDraft(
      editing && draft
        ? {
            ...fresh,
            // A new kind starts from its own settings; the name stays unless it
            // was still following the old variant.
            title: draft.titleFollowsVariant ? fresh.title : draft.title,
            titleFollowsVariant: draft.titleFollowsVariant,
            itemLimit: draft.itemLimit,
            // A row of collections can't be the hero.
            hero: draft.hero && !holdsCollections(fresh.sectionType),
            webOnly: draft.webOnly,
          }
        : fresh,
    );
    setStep("form");
  }

  async function run(action: () => Promise<void>) {
    if (busyRef.current) return;
    busyRef.current = true;
    setBusy(true);
    try {
      await action();
    } finally {
      busyRef.current = false;
      if (mounted.current) setBusy(false);
    }
  }

  function submit() {
    if (!draft || !settled || conflict || !canSave) return;
    const finished = {
      ...settled,
      title: savedTitle(draft, catalog, collectionChoices.current?.title),
      extraLibraryIds: copies,
    };
    void run(async () => {
      try {
        // Closed while saving: the page may have opened another dialog since,
        // which this one's onSaved and onClose would act on.
        if (session) {
          await adapter.save(session, finished);
          if (!mounted.current) return;
          onSaved([]);
        } else {
          const { newIds } = await adapter.create(finished);
          if (!mounted.current) return;
          onSaved(newIds);
        }
        onClose();
      } catch (error) {
        if (error instanceof RowChangedError) {
          if (mounted.current) setConflict(true);
          return;
        }
        toast.error(
          errorMessage(
            error,
            session ? t("web.home.addRow.saveFailed") : t("web.home.addRow.addFailed"),
          ),
        );
      }
    });
  }

  function reloadRow() {
    if (!session || !draft || !original) return;
    void run(async () => {
      try {
        const next = await adapter.reloadEdit(session);
        if (!mounted.current) return;
        const upstream = draftFromRow(next.row, catalog);
        const merged = mergeReloadedDraft(original, draft, upstream);
        setSession(next);
        setOriginal(upstream);
        setDraft(merged.draft);
        setChangedUpstream(merged.changedUpstream);
        setConflict(false);
      } catch (error) {
        toast.error(errorMessage(error, t("web.home.addRow.reloadFailed")));
      }
    });
  }

  const changing = editing && step === "pick";
  // Step 2 of Add row goes back to the picker; the Change picker goes back to Edit row.
  const back =
    step === "form" && !editing
      ? (initialSeed?.back ?? {
          label: t("web.home.addRow.allRows"),
          onClick: () => setStep("pick"),
        })
      : changing
        ? { label: t("web.home.addRow.editRow"), onClick: () => setStep("form") }
        : null;
  let title: string;
  let description: ReactNode;
  if (step === "pick") {
    title = changing ? t("web.home.addRow.changeTitle") : t("web.home.addRow.addTitle", { page });
    description = changing
      ? t("web.home.addRow.changeDescription")
      : phone
        ? t("web.home.addRow.pickDescriptionPhone", { page })
        : t("web.home.addRow.pickDescription");
  } else if (editing) {
    title = t("web.home.addRow.editRow");
    // A profile that changed the row has it locked, so an admin's edit doesn't
    // reach it, nor a profile that turned off server updates.
    description =
      adapter.surface === "profile"
        ? t("web.home.addRow.editDescriptionProfile")
        : t("web.home.addRow.editDescription", { page });
  } else {
    const type = draft?.sectionType ?? "";
    title = rowKindLabel(type);
    if (type === "collection") {
      description = t("web.home.addRow.collectionDescription", {
        link: (chunks) => (
          <Link to={collections.href} className="text-foreground underline underline-offset-2">
            {chunks}
          </Link>
        ),
      });
    } else if (type === "custom_filter") {
      description = t("web.home.addRow.customFilterDescription");
    } else {
      description = isPersonalRowKind(type)
        ? t("web.home.addRow.personalSentence", { sentence: rowKindSentence(type) })
        : rowKindSentence(type);
    }
  }

  // The footer's left side: progress while adding, Delete row… while editing.
  let footerStart: ReactNode = <span />;
  if (!editing) {
    footerStart =
      step === "pick" ? (
        <StepCount step={1}>{t("web.home.addRow.footerPickStep", { page })}</StepCount>
      ) : (
        <StepCount step={2}>
          {copies.length > 0
            ? t("web.home.addRow.footerFormStepCopies")
            : t("web.home.addRow.footerFormStep", { page })}
        </StepCount>
      );
  } else if (step === "form") {
    footerStart = (
      <Button
        type="button"
        variant="ghost"
        className="text-destructive hover:text-destructive -ms-3"
        disabled={busy || !onDelete}
        onClick={() => session && onDelete?.(session)}
      >
        <Trash2 aria-hidden className="size-4" />
        {deleteLabel ?? t("web.home.addRow.deleteRow")}
      </Button>
    );
  }

  return (
    // Focus goes back to whatever opened the dialog: Add row, or the row's ⋯.
    <StepDialog
      size={step === "pick" ? "picker" : "form"}
      onClose={onClose}
      onOpenFocus={() => {
        if (step === "pick") searchRef.current?.focus();
        else headingRef.current?.focus();
      }}
      back={back}
      title={title}
      titleRef={headingRef}
      description={description}
      header={
        step === "pick" ? (
          <div className="relative mt-3">
            <Search
              aria-hidden
              className="text-muted-foreground absolute start-3.5 top-1/2 size-4 -translate-y-1/2"
            />
            <Input
              ref={searchRef}
              type="search"
              aria-label={t("web.home.addRow.searchRows")}
              placeholder={
                phone ? t("web.home.addRow.searchRows") : t("web.home.addRow.searchRowsPlaceholder")
              }
              className="h-11 ps-10"
              value={query}
              onChange={(event) => setQuery(event.target.value)}
            />
          </div>
        ) : null
      }
      notice={
        step === "form" && editing && (conflict || changedUpstream.length > 0) ? (
          <div
            role={conflict ? "alert" : "status"}
            className={cn(
              "flex items-center gap-3 border-t px-5 py-3 text-sm sm:px-7",
              conflict ? "border-warning/40 bg-warning/10" : "border-border",
            )}
          >
            <p className="min-w-0 flex-1">
              {conflict
                ? t("web.home.addRow.conflict")
                : t("web.home.addRow.changedElsewhere", {
                    fields: joinList(changedUpstream.map((field) => t(DRAFT_FIELD_LABELS[field]))),
                  })}
            </p>
            {conflict ? (
              <Button type="button" size="sm" variant="outline" disabled={busy} onClick={reloadRow}>
                {t("web.home.addRow.reloadRow")}
              </Button>
            ) : null}
          </div>
        ) : null
      }
      footerStart={footerStart}
      actions={
        step === "form" ? (
          <Button type="button" disabled={busy || conflict || !canSave} onClick={submit}>
            {editing ? (
              t("web.home.addRow.save")
            ) : (
              <>
                <Plus aria-hidden className="size-4" />
                {copies.length > 0
                  ? t("web.home.addRow.addToPages", { count: copies.length + 1 })
                  : t("web.home.addRow.addRow")}
              </>
            )}
          </Button>
        ) : null
      }
    >
      {step === "pick" ? (
        <div className="border-border flex min-h-0 flex-1 flex-col border-t pt-3 lg:pt-0">
          {catalog ? (
            <RowPicker
              groups={groups}
              query={query}
              onClearSearch={() => {
                setQuery("");
                searchRef.current?.focus();
              }}
              pageLabel={page}
              typesOnPage={typesOnPage}
              narrow={narrow}
              onPick={pick}
            />
          ) : (
            <p role="status" className="text-muted-foreground px-7 py-10 text-sm">
              {catalogFailed
                ? t("web.home.addRow.catalogFailed")
                : t("web.home.addRow.catalogLoading")}
            </p>
          )}
        </div>
      ) : draft ? (
        <div className="min-h-0 flex-1 overflow-y-auto px-5 pb-6 sm:px-7">
          <RowForm
            draft={draft}
            onChange={setDraft}
            catalog={catalog}
            preview={preview}
            liveLabel={
              editing ? t("web.home.addRow.livePreview") : t("web.home.addRow.livePreviewAdd")
            }
            previewOffText={previewOffText}
            collectionChoices={collectionChoices}
            shows={
              editing
                ? {
                    label: showsLabel(draft.sectionType, draft.config),
                    sentence: sentenceWithoutStop(rowKindSentence(draft.sectionType)),
                    origin:
                      adapter.surface === "profile" && session ? rowOrigin(session.row) : undefined,
                    onChange: session?.kindLocked ? undefined : () => setStep("pick"),
                  }
                : undefined
            }
            variantLocked={locked}
            libraries={libraries}
            onLibraryPage={adapter.page.kind === "library"}
            onVariant={(presetKey) => setDraft(withVariant(draft, def, presetKey))}
            libraryPages={copyPages}
            contentLocked={session?.kindLocked}
            webOnlyChoice={adapter.capabilities.webOnlyHero === true}
            libraryChoice={
              rowLibraries && {
                ...rowLibraries,
                problem: libraryProblem,
                withNextUp: leadsNextUp(draft, session?.row.id, adapter.rows),
              }
            }
          />
          {locksRows && session && !session.row.own ? (
            <LockNote locked={session.row.locked === true} />
          ) : null}
        </div>
      ) : null}
    </StepDialog>
  );
}
