import type { PersonalizedSorts } from "@/lib/querySortOptions";
import { useState, type RefObject } from "react";

import { createEmptyQueryDefinition, type QueryDefinition } from "@/api/types";
import type { GuidedFormState } from "@/components/collections/CollectionGuidedRulesEditor";
import CollectionGuidedRulesEditor from "@/components/collections/CollectionGuidedRulesEditor";
import { GUIDED_UNAVAILABLE_MESSAGE } from "@/components/collections/guidedRepresentable";
import CollectionRulesEditor from "@/components/collections/CollectionRulesEditor";
import type { QuerySortRelevanceScope } from "@/lib/querySortOptions";
import type { CatalogSearchState } from "@/pages/catalogSearchParams";
import { Button } from "@/components/ui/button";
import { PortalContainerContext } from "@/components/ui/portal-container-context";
import { ScrollArea } from "@/components/ui/scroll-area";
import {
  Sheet,
  SheetClose,
  SheetContent,
  SheetDescription,
  SheetFooter,
  SheetHeader,
  SheetTitle,
} from "@/components/ui/sheet";
import type { CatalogFiltersResponse } from "@/api/types";
import { useT } from "@/i18n";

/** Default secondary filter values for "Clear All". */
const EMPTY_SECONDARY_FILTERS: Partial<GuidedFormState> = {
  libraryIds: [],
  genres: [],
  decade: "",
  yearFrom: "",
  yearTo: "",
  minRating: "",
  contentRating: "",
  originalLanguages: [],
  actor: "",
  director: "",
  writer: "",
  producer: "",
  author: "",
  narrator: "",
  series: "",
  studio: "",
  network: "",
  country: "",
  status: "",
  watchStatus: "",
  addedInLast: "",
  releasedInLast: "",
  fourK: false,
  hdr: false,
  dolbyVision: false,
};

interface CatalogFilterSheetProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /**
   * The control that opened the sheet. It sits outside the sheet's root, so
   * Radix has no trigger to give focus back to; the sheet does it on close.
   */
  returnFocusRef?: RefObject<HTMLElement | null>;
  state: GuidedFormState;
  onUpdate: (patch: Partial<GuidedFormState>) => void;
  libraries: Array<{ id: number; name: string }>;
  allowLibrarySelection: boolean;
  showMediaScopeSelector?: boolean;
  allowPersonalizedFilters: boolean;
  allowPersonalizedSorts: PersonalizedSorts;
  sortRelevanceScope?: QuerySortRelevanceScope;
  editorMode: "guided" | "advanced";
  onEditorModeChange: (mode: "guided" | "advanced") => void;
  /**
   * False hides Advanced's Sort by. A search sorts from the toolbar, which
   * offers Relevance; Advanced's list has no Relevance and would show the
   * Date Added placeholder instead. Guided never shows a sort here.
   */
  showAdvancedSort?: boolean;
  /** False when the rules use options Guided can't show; Guided is then off. */
  guidedAvailable?: boolean;
  queryDefinition: QueryDefinition;
  onQueryDefinitionChange: (qd: QueryDefinition) => void;
  filters?: CatalogFiltersResponse;
  filtersLoading?: boolean;
  libraryType?: string;
  // Forwarded into the editor so audiobook-native facet sections can
  // typeahead-search /api/v2/catalog/filters/search at the same scope.
  catalogState?: CatalogSearchState;
}

export default function CatalogFilterSheet({
  open,
  onOpenChange,
  returnFocusRef,
  onUpdate,
  libraries,
  allowLibrarySelection,
  showMediaScopeSelector = true,
  allowPersonalizedFilters,
  allowPersonalizedSorts,
  sortRelevanceScope,
  editorMode,
  onEditorModeChange,
  showAdvancedSort = true,
  guidedAvailable = true,
  queryDefinition,
  onQueryDefinitionChange,
  filters,
  filtersLoading = false,
  libraryType,
  catalogState,
}: CatalogFilterSheetProps) {
  const t = useT();
  // Portal container inside the Sheet's DOM so that react-remove-scroll
  // (activated by the Dialog/Sheet) does not block scroll events inside
  // dropdown listboxes opened by filter controls.
  const [portalContainer, setPortalContainer] = useState<HTMLElement | null>(null);

  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent
        side="right"
        className="catalog-filter-sheet flex w-full flex-col gap-2 ps-(--safe-start) pe-(--safe-end) pt-[env(safe-area-inset-top)] pb-[env(safe-area-inset-bottom)] sm:max-w-md lg:gap-4 max-lg:[&_[data-slot=select-trigger]]:min-h-11 max-lg:[&_[data-variant][data-size]]:min-h-11"
        showCloseButton={false}
        onCloseAutoFocus={(event) => {
          const opener = returnFocusRef?.current;
          if (!opener) return;
          event.preventDefault();
          opener.focus();
        }}
      >
        {/* Invisible portal mount point — must be inside SheetContent so that
            react-remove-scroll considers popover scroll events as "inside" the
            dialog and does not cancel them. */}
        <div
          ref={setPortalContainer}
          aria-hidden="true"
          className="pointer-events-none absolute size-0"
        />

        <PortalContainerContext.Provider value={portalContainer}>
          <SheetHeader className="border-b pb-3 [@media(max-height:30rem)]:max-h-[32dvh] [@media(max-height:30rem)]:overflow-y-auto">
            {/* The mode buttons drop below the text on a narrow phone rather than
                squeezing the title and subtitle into a column a few letters wide. */}
            <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-2">
              <div className="grow basis-40">
                <SheetTitle>{t("web.catalog.filters.heading")}</SheetTitle>
                <SheetDescription>{t("web.catalog.filters.subtitle")}</SheetDescription>
              </div>
              <div className="flex flex-wrap items-center gap-1">
                <Button
                  type="button"
                  variant={editorMode === "guided" ? "default" : "outline"}
                  size="xs"
                  onClick={() => onEditorModeChange("guided")}
                  disabled={!guidedAvailable}
                >
                  {t("web.catalog.filters.guided")}
                </Button>
                <Button
                  type="button"
                  variant={editorMode === "advanced" ? "default" : "outline"}
                  size="xs"
                  onClick={() => onEditorModeChange("advanced")}
                >
                  {t("web.catalog.filters.advanced")}
                </Button>
              </div>
            </div>
            {guidedAvailable ? null : (
              <p className="text-muted-foreground text-xs">{t(GUIDED_UNAVAILABLE_MESSAGE)}</p>
            )}
          </SheetHeader>

          <ScrollArea className="min-h-0 flex-1">
            <div className="space-y-4 px-4 pb-4">
              {editorMode === "advanced" ? (
                <CollectionRulesEditor
                  value={queryDefinition ?? createEmptyQueryDefinition()}
                  onChange={onQueryDefinitionChange}
                  libraries={libraries}
                  allowLibrarySelection={allowLibrarySelection}
                  showMediaScopeSelector={showMediaScopeSelector}
                  allowPersonalizedFilters={allowPersonalizedFilters}
                  allowPersonalizedSorts={allowPersonalizedSorts}
                  sortRelevanceScope={sortRelevanceScope}
                  showSortControls={showAdvancedSort}
                />
              ) : (
                <CollectionGuidedRulesEditor
                  value={queryDefinition ?? createEmptyQueryDefinition()}
                  onChange={onQueryDefinitionChange}
                  libraries={libraries}
                  allowLibrarySelection={allowLibrarySelection}
                  showMediaScopeSelector={showMediaScopeSelector}
                  allowPersonalizedFilters={allowPersonalizedFilters}
                  allowPersonalizedSorts={allowPersonalizedSorts}
                  sortRelevanceScope={sortRelevanceScope}
                  showSortControls={false}
                  filters={filters}
                  filtersLoading={filtersLoading}
                  libraryType={libraryType}
                  catalogState={catalogState}
                />
              )}
            </div>
          </ScrollArea>

          <SheetFooter className="flex-row flex-wrap justify-between border-t pt-4">
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => onUpdate(EMPTY_SECONDARY_FILTERS)}
            >
              {t("web.catalog.filters.clearAll")}
            </Button>
            <SheetClose asChild>
              <Button type="button" size="sm">
                {t("common.done")}
              </Button>
            </SheetClose>
          </SheetFooter>
        </PortalContainerContext.Provider>
      </SheetContent>
    </Sheet>
  );
}
