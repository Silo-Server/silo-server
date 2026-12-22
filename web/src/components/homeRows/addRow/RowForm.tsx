import { useId } from "react";
import { queryDefinitionFromSectionConfig } from "@/api/types";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import type { PreviewState } from "@/hooks/queries/homeRows/useRowPreview";
import type { CollectionOption } from "@/hooks/queries/useAllUserCollections";
import { useT } from "@/i18n";
import { findMatchingPreset, presetShortText, type RecipeCatalogResponse } from "@/lib/recipes";
import { ruleSortSummary } from "@/lib/homeRows/describe";
import {
  findRecipe,
  savedTitle,
  withCollection,
  withRules,
  withTitle,
  type RowDraft,
} from "@/lib/homeRows/rowDraft";
import { BULK_LIBRARY_LIMIT } from "@/lib/homeRows/bulkCopy";
import type { LibraryPage, RowCollections } from "@/lib/homeRows/types";
import { variantFamily } from "@/lib/homeRows/variants";
import { FILTER_SECTION_TYPES } from "@/lib/sectionTypes";
import { collectionRefsOf, withCollectionRefs } from "@/lib/homeRows/collectionList";
import { holdsCollections } from "@/lib/sectionTypes";
import { libraryScopeIds, type LibraryChoiceProblem } from "@/lib/homeRows/libraryChoice";
import type { RowLibraries } from "@/lib/homeRows/types";
import { CollectionPicker } from "./CollectionPicker";
import { CollectionsRowEditor } from "./CollectionsRowEditor";
import { LibraryChoiceField } from "./LibraryChoiceField";
import { CuratedTitlesEditor } from "./CuratedTitlesEditor";
import { LibraryPageChips } from "./LibraryPageChips";
import { ParamFields, type ParamLibrary } from "./ParamFields";
import { MoreOptions } from "./MoreOptions";
import { RowPreview } from "./RowPreview";
import { RuleBuilder, RuleSortField } from "./RuleBuilder";
import { ShowsSummary } from "./ShowsSummary";
import { VariantChoice } from "./VariantChoice";
import type { RowOrigin } from "@/lib/homeRows/rowOrigin";

export interface ShowsLine {
  label: string;
  sentence: string;
  origin?: RowOrigin;
  onChange?: () => void;
}

/** Where a collection row's collection comes from, and which are already on the page. */
export interface CollectionChoices {
  collections: RowCollections;
  onPageIds: ReadonlySet<string>;
  pageLabel: string;
  /** The collection the draft shows now as this surface reads it, or "". */
  value: string;
  /** The collection the draft shows now, when it is in the list. */
  current: CollectionOption | undefined;
}

/** Kinds built with their own control, which comes before the preview. */
const CONTROL_KINDS: ReadonlySet<string> = new Set([
  "collection",
  "collection_posters",
  "admin_curated_list",
  ...FILTER_SECTION_TYPES,
]);

function itemIds(config: Record<string, unknown>): string[] {
  return Array.isArray(config.item_ids)
    ? config.item_ids.filter((id): id is string => typeof id === "string")
    : [];
}

/**
 * The control a kind is built with, when it is more than a variant: a
 * collection picker, the rule builder (with its order under More options),
 * or an Editor's Picks title list. These come before the preview, which
 * shows what they produce.
 */
function KindControl({
  draft,
  onChange,
  choices,
  libraries,
  libraryChoice,
}: {
  draft: RowDraft;
  onChange: (draft: RowDraft) => void;
  choices: CollectionChoices;
  libraries: ParamLibrary[];
  libraryChoice?: RowLibraries;
}) {
  if (draft.sectionType === "collection") {
    return (
      <CollectionPicker
        collections={choices.collections}
        value={choices.value}
        onPageIds={choices.onPageIds}
        pageLabel={choices.pageLabel}
        onPick={(option) => onChange(withCollection(draft, option, choices.current?.title))}
      />
    );
  }
  if (draft.sectionType === "collection_posters") {
    return (
      <CollectionsRowEditor
        collections={choices.collections}
        refs={collectionRefsOf(draft.config)}
        onChange={(refs) => onChange({ ...draft, config: withCollectionRefs(draft.config, refs) })}
      />
    );
  }
  if (FILTER_SECTION_TYPES.has(draft.sectionType)) {
    return (
      <RuleBuilder
        value={queryDefinitionFromSectionConfig(draft.config)}
        onChange={(query) => onChange(withRules(draft, query))}
        libraries={libraries}
        allowPersonalized
        scopeLibraryIds={libraryChoice && libraryScopeIds(draft.config, libraryChoice.libraries)}
      />
    );
  }
  if (draft.sectionType === "admin_curated_list") {
    return (
      <CuratedTitlesEditor
        itemIds={itemIds(draft.config)}
        onChange={(ids) => onChange({ ...draft, config: { ...draft.config, item_ids: ids } })}
      />
    );
  }
  return null;
}

/**
 * Step 2 and Edit row, top to bottom: the live preview, (Edit) what the row
 * shows, the one choice that matters, the row's name, (Add row on a library
 * page) the other library pages, then More options.
 * Collection, rule and Editor's Picks rows put their control above the
 * preview instead.
 */
export function RowForm({
  draft,
  onChange,
  catalog,
  preview,
  liveLabel,
  previewOffText,
  shows,
  variantLocked,
  libraries,
  onLibraryPage,
  onVariant,
  collectionChoices,
  libraryPages,
  contentLocked = false,
  webOnlyChoice = false,
  libraryChoice,
}: {
  draft: RowDraft;
  onChange: (draft: RowDraft) => void;
  catalog: RecipeCatalogResponse | undefined;
  preview: PreviewState;
  liveLabel: string;
  previewOffText: string;
  /** Edit row only. */
  shows?: ShowsLine;
  /** No variant control: Continue Reading rows. */
  variantLocked: boolean;
  libraries: ParamLibrary[];
  onLibraryPage: boolean;
  onVariant: (presetKey: string) => void;
  collectionChoices: CollectionChoices;
  /** Add row on a library page, for a kind that can be copied: the pages it may also go to. */
  libraryPages?: { pages: LibraryPage[]; currentId: number };
  /**
   * What the row shows can't change (a server row on Settings > Home Screen):
   * no collection picker, rules or title list, and no rule order.
   */
  contentLocked?: boolean;
  /** A hero row may be kept off the apps (admin, on a server that supports it). */
  webOnlyChoice?: boolean;
  /** A Home row of titles on a server with library choices: the Libraries control. */
  libraryChoice?: RowLibraries & { problem: LibraryChoiceProblem | null };
}) {
  const t = useT();
  const nameId = useId();
  const family = variantLocked ? undefined : variantFamily(draft.sectionType);
  const rules = FILTER_SECTION_TYPES.has(draft.sectionType);
  const control = contentLocked ? null : (
    <KindControl
      draft={draft}
      onChange={onChange}
      choices={collectionChoices}
      libraries={libraries}
      libraryChoice={libraryChoice}
    />
  );
  const setConfig = (config: Record<string, unknown>) => onChange({ ...draft, config });
  const fieldProps = {
    sectionType: draft.sectionType,
    config: draft.config,
    onChange: setConfig,
    libraries,
    onLibraryPage,
    librariesElsewhere: libraryChoice !== undefined,
  };
  const fallbackTitle = collectionChoices.current?.title;
  const def = findRecipe(catalog, draft.sectionType);
  // Collection, rule and Editor's Picks rows show their own control instead.
  // A preset describes the row only while the row sets nothing beyond the
  // preset's params; a custom rating floor would make its text wrong.
  const matched =
    def && !CONTROL_KINDS.has(draft.sectionType)
      ? findMatchingPreset(def, draft.config)
      : undefined;
  const preset =
    matched && Object.keys(draft.config).every((key) => key in matched.default_params)
      ? matched
      : undefined;
  let nameHelp: string | null = null;
  if (draft.sectionType === "collection" && draft.titleFollowsVariant) {
    nameHelp = t("web.home.addRow.form.nameFromCollection");
  } else if (family && draft.titleFollowsVariant) {
    nameHelp = t("web.home.addRow.form.nameFollows", { variant: t(family.follows) });
  }
  const previewStrip = (
    <RowPreview
      title={draft.title.trim() || savedTitle(draft, catalog, fallbackTitle)}
      sectionType={draft.sectionType}
      state={preview}
      liveLabel={liveLabel}
      offText={previewOffText}
      countUpTo={rules ? draft.itemLimit : undefined}
      rule={preset ? presetShortText(preset) : undefined}
    />
  );
  const showsLine = shows ? (
    <ShowsSummary
      sectionType={draft.sectionType}
      kindChangeable={draft.sectionType === "continue_watching" && !variantLocked}
      {...shows}
      librariesChangeable={libraryChoice !== undefined}
    />
  ) : null;
  return (
    // minmax(0,1fr): a truncated line or a wide control can't widen the form past a phone screen.
    <div className="grid grid-cols-[minmax(0,1fr)] gap-5">
      {CONTROL_KINDS.has(draft.sectionType) ? (
        <>
          {showsLine}
          {control}
          {previewStrip}
        </>
      ) : (
        <>
          {previewStrip}
          {showsLine}
        </>
      )}
      {family ? (
        <VariantChoice
          sectionType={draft.sectionType}
          config={draft.config}
          presets={def?.presets}
          onChange={onVariant}
        />
      ) : null}
      <ParamFields {...fieldProps} slot="primary" />
      {libraryChoice ? (
        <LibraryChoiceField
          sectionType={draft.sectionType}
          config={draft.config}
          onChange={setConfig}
          libraries={libraryChoice.libraries}
          homeExcluded={libraryChoice.homeExcluded}
          problem={libraryChoice.problem}
          withNextUp={
            draft.sectionType === "continue_watching" &&
            draft.config.continue_type !== "listening" &&
            draft.config.continue_type !== "reading"
          }
        />
      ) : null}
      <div className="grid gap-2">
        <Label htmlFor={nameId}>{t("web.home.addRow.form.rowName")}</Label>
        <Input
          id={nameId}
          className="h-10 text-[0.9375rem]"
          value={draft.title}
          placeholder={savedTitle({ ...draft, title: "" }, catalog, fallbackTitle)}
          onChange={(event) => onChange(withTitle(draft, event.target.value))}
        />
        {nameHelp ? <p className="text-muted-foreground text-[0.8125rem]">{nameHelp}</p> : null}
      </div>
      {libraryPages ? (
        <LibraryPageChips
          pages={libraryPages.pages}
          currentId={libraryPages.currentId}
          currentNote={t("web.home.addRow.pages.thisPage")}
          selectedIds={draft.extraLibraryIds ?? []}
          onChange={(extraLibraryIds) => onChange({ ...draft, extraLibraryIds })}
          // The new row on this page is one of the pages the request adds to.
          maxSelected={BULK_LIBRARY_LIMIT - 1}
          disabled={draft.hero}
          help={draft.hero ? t("web.home.addRow.pages.helpHero") : t("web.home.addRow.pages.help")}
        />
      ) : null}
      {/* A row of collections shows every collection it lists and can't be the hero, so it has no more options. */}
      {holdsCollections(draft.sectionType) ? null : (
        <MoreOptions
          itemLimit={draft.itemLimit}
          hero={draft.hero}
          webOnly={webOnlyChoice && draft.webOnly === true}
          onWebOnlyChange={webOnlyChoice ? (webOnly) => onChange({ ...draft, webOnly }) : undefined}
          summary={rules ? ruleSortSummary(draft.config) : undefined}
          onItemLimitChange={(itemLimit) => onChange({ ...draft, itemLimit })}
          // A hero row stays on this page alone, so turning it on drops the other pages.
          onHeroChange={(hero) =>
            onChange({ ...draft, hero, ...(hero ? { extraLibraryIds: [] } : {}) })
          }
        >
          {rules && !contentLocked ? (
            <RuleSortField
              value={queryDefinitionFromSectionConfig(draft.config)}
              onChange={(query) => onChange(withRules(draft, query))}
              allowPersonalized
            />
          ) : null}
          <ParamFields {...fieldProps} slot="more" />
        </MoreOptions>
      )}
    </div>
  );
}
