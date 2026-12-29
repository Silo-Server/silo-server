import { useLayoutEffect, useMemo, useRef, useState } from "react";
import type { PageSectionConfig } from "@/api/types";
import {
  useAdminSectionCapabilities,
  useDeleteSection,
  useDeleteSections,
  useRestoreDefaultSections,
} from "@/hooks/queries/sections";
import { fetchRecipeCatalog } from "@/lib/recipes";
import { useQuery } from "@tanstack/react-query";
import { useAdminCollections } from "@/hooks/queries/admin/collections";
import { useAdminLibraries } from "@/hooks/queries/admin/libraries";
import {
  useAdminHomeRows,
  type BatchFailure,
  type ShownBatchResult,
} from "@/hooks/queries/homeRows/useAdminHomeRows";
import { useOnNowAdminRows } from "@/hooks/queries/admin/onNowHomeRows";
import { Copy, Pencil, RotateCcw, SquareCheckBig, Star, StarOff, Trash2 } from "lucide-react";

import { toast } from "sonner";
import {
  adminSectionMutationMessage,
  fetchAdminSectionSnapshot,
  fetchAdminSectionDeleteTargets,
  fetchAdminSections,
  type LibraryRestoreFailure,
} from "@/api/adminSections";
import { V2ProblemError } from "@/api/v2/request";
import { HomeRowsPage, type SharedRowMenuItems } from "@/components/homeRows/HomeRowsPage";
import { AdminNextUpDefaultsCard } from "@/components/homeRows/AdminNextUpDefaultsCard";
import { DeleteRowDialog, DeleteRowsDialog } from "@/components/homeRows/DeleteRowDialog";
import type { PageMoreMenuItem } from "@/components/calm/PageMoreMenu";
import { RestoreDialog } from "@/components/homeRows/RestoreDialog";
import { MAX_SELECTED_ROWS, SelectModeBar } from "@/components/homeRows/SelectModeBar";
import { AddRowDialog } from "@/components/homeRows/addRow/AddRowDialog";
import { AddToOtherLibrariesDialog } from "@/components/homeRows/AddToOtherLibrariesDialog";
import { canCopyToLibraries, copyTargetPages } from "@/lib/homeRows/bulkCopy";
import { collectionKind, type CollectionSummary } from "@/lib/homeRows/describe";
import { useAppLanguage } from "@/i18n";
import type { ActionMenuItem } from "@/components/calm/ActionMenu";
import { useNewRowHighlight } from "@/components/homeRows/useNewRowHighlight";
import { useRowFocus } from "@/components/homeRows/useRowFocus";
import { useRowDialog, useRowLinks } from "@/components/homeRows/useRowLinks";
import { libraryPagesOf, pageLabel, pageParam } from "@/lib/homeRows/pages";
import type { HomeRow, LibraryPage, PageRef } from "@/lib/homeRows/types";
import { updateCheckboxSelection } from "@/lib/checkboxSelection";
import { Button } from "@/components/ui/button";
import { useT, type Translate } from "@/i18n";
import { useHomeRowTitle, useSectionTitle } from "@/lib/sectionTitle";
import { canBeHero, holdsCollections } from "@/lib/sectionTypes";

type RowTitle = ReturnType<typeof useHomeRowTitle>;

function batchFailureText(
  t: Translate,
  rowTitle: RowTitle,
  { title: stored, titleKey, reason, message }: BatchFailure,
) {
  const title = rowTitle({ title: stored, titleKey });
  if (reason === "changed") return t("web.admin.homeRows.select.rowChanged", { title });
  return t("web.admin.homeRows.select.rowFailed", { title, message });
}

/** Reports a select-mode Turn on / Turn off, naming every row left as it was. */
function reportShownBatch(
  t: Translate,
  rowTitle: RowTitle,
  { changedIds, failures }: ShownBatchResult,
  shown: boolean,
) {
  const attempted = changedIds.length + failures.length;
  const description = failures.map((failure) => batchFailureText(t, rowTitle, failure)).join(" ");
  if (attempted === 0)
    toast.success(
      t(shown ? "web.admin.homeRows.select.alreadyOn" : "web.admin.homeRows.select.alreadyOff"),
    );
  else if (failures.length === 0)
    toast.success(
      t(shown ? "web.admin.homeRows.select.turnedOn" : "web.admin.homeRows.select.turnedOff", {
        count: changedIds.length,
      }),
    );
  else if (changedIds.length > 0)
    toast.warning(
      t(
        shown
          ? "web.admin.homeRows.select.turnedOnPartial"
          : "web.admin.homeRows.select.turnedOffPartial",
        {
          count: attempted,
          done_text: changedIds.length,
        },
      ),
      { description },
    );
  else
    toast.error(
      t(
        shown
          ? "web.admin.homeRows.select.turnOnFailed"
          : "web.admin.homeRows.select.turnOffFailed",
        { count: attempted },
      ),
      { description },
    );
}

/**
 * Reports a restore: the library pages confirmed restored in the title, then
 * those that kept their rows and those whose restore Silo couldn't confirm, each named
 * with the reason.
 */
function reportRestore(
  t: Translate,
  page: PageRef,
  pageLabel: string,
  alsoPages: LibraryPage[],
  failures: LibraryRestoreFailure[],
) {
  // From Home the other pages are all library pages; from a library page, the other ones.
  const fromHome = page.kind === "home";
  const restored = alsoPages.length - failures.length;
  let title: string;
  if (restored === 0) title = t("web.admin.homeRows.restore.done", { page: pageLabel });
  else
    title = t(
      fromHome
        ? "web.admin.homeRows.restore.doneWithLibraryPages"
        : "web.admin.homeRows.restore.doneWithOtherLibraryPages",
      { count: restored, page: pageLabel },
    );
  if (failures.length === 0) {
    toast.success(title);
    return;
  }
  const failed = failures.filter((failure) => failure.outcome === "failed").length;
  const unknown = failures.length - failed;
  const outcomes = [
    failed > 0
      ? t(
          fromHome
            ? "web.admin.homeRows.restore.libraryPagesKept"
            : "web.admin.homeRows.restore.otherLibraryPagesKept",
          {
            count: failed,
          },
        )
      : null,
    unknown > 0
      ? t(
          fromHome
            ? "web.admin.homeRows.restore.libraryPagesUnknown"
            : "web.admin.homeRows.restore.otherLibraryPagesUnknown",
          {
            count: unknown,
          },
        )
      : null,
  ].filter(Boolean);
  const description = failures
    .map(({ libraryId, error, outcome }) => {
      const label =
        alsoPages.find((page) => page.id === libraryId)?.label ??
        t("web.admin.homeRows.restore.libraryFallback", { id: libraryId });
      if (outcome === "unknown") return t("web.admin.homeRows.restore.pageUnknown", { label });
      return t("web.admin.homeRows.restore.pageFailed", {
        label,
        message: adminSectionMutationMessage(error, t("web.admin.homeRows.restore.failed")),
      });
    })
    .join(" ");
  toast.warning([title, ...outcomes].join(" "), { description });
}

export default function AdminHomeRows() {
  const t = useT();
  const rowTitle = useHomeRowTitle();
  const sectionTitle = useSectionTitle();
  // Home's On Now rows are listed among its sections and saved apart from them.
  const {
    adapter,
    onNow,
    deleteOnNow,
    loadFailed: onNowFailed,
    retry: retryOnNow,
  } = useOnNowAdminRows(useAdminHomeRows());
  const { scope, serverCapabilities: capabilities } = adapter;
  const capabilitiesFailed = useAdminSectionCapabilities().isError;
  const activeLibraryId = adapter.libraryId ?? null;
  const currentPageKey = pageParam(adapter.page);
  const currentPageLabel = pageLabel(adapter.page, adapter.pages);
  const { data: librariesData } = useAdminLibraries();
  const librariesList = useMemo(() => librariesData ?? [], [librariesData]);
  const focus = useRowFocus(adapter.rows, adapter.pending);
  const [snapshotLoading, setSnapshotLoading] = useState(false);
  const snapshotRequest = useRef(0);
  // A row or order read started on one page must not open a dialog, or arm a
  // confirmation, after the admin has moved to another page.
  useLayoutEffect(() => {
    snapshotRequest.current++;
  }, [currentPageKey]);
  const [deleteETag, setDeleteETag] = useState<string | null>(null);
  const [deleteConflict, setDeleteConflict] = useState(false);
  const deletedRow = useRef(false);
  const [deleteTargets, setDeleteTargets] = useState<
    Awaited<ReturnType<typeof fetchAdminSectionDeleteTargets>>
  >([]);
  // The page's rows and version as Restore read them: the dialog names what
  // this version holds, and the restore is checked against the same version.
  const [restoreSnapshot, setRestoreSnapshot] = useState<
    | (Awaited<ReturnType<typeof fetchAdminSections>> & {
        scope: typeof scope;
        libraryId: number | undefined;
      })
    | null
  >(null);
  const [restoreConflict, setRestoreConflict] = useState(false);
  const { data: collectionsData } = useAdminCollections();
  const { data: recipeCatalog, isError: recipeCatalogFailed } = useQuery({
    queryKey: ["recipe-catalog"],
    queryFn: fetchRecipeCatalog,
    staleTime: 5 * 60 * 1000,
  });
  // Every library collection, hidden ones included: a row may show one the picker no longer offers.
  // Each summary's collection type is translated text; rebuild it on a language change.
  const language = useAppLanguage();
  const collectionSummaries = useMemo(
    () =>
      new Map<string, CollectionSummary>(
        (collectionsData ?? []).map((collection) => [
          collection.id,
          { title: collection.title, kind: collectionKind(collection.collection_type) },
        ]),
      ),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- `language` changes what collectionKind() returns.
    [collectionsData, language],
  );
  const [confirmDeleteSection, setConfirmDeleteSection] = useState<PageSectionConfig | null>(null);
  const [confirmDeleteSelected, setConfirmDeleteSelected] = useState(false);
  // ⋯ Delete on an On Now row: the row being deleted.
  const [deletingOnNow, setDeletingOnNow] = useState<HomeRow | null>(null);
  const [deletingOnNowBusy, setDeletingOnNowBusy] = useState(false);
  // The On Now rows a bulk delete takes, as selected when it was asked.
  const [deleteOnNowIds, setDeleteOnNowIds] = useState<string[]>([]);
  const [selectMode, setSelectMode] = useState(false);
  // Selection belongs to one page; switching pages starts with nothing selected.
  const [selection, setSelection] = useState<{ page: string; ids: Set<string> }>({
    page: currentPageKey,
    ids: new Set(),
  });
  const selectedSectionIds = useMemo(
    () => (selection.page === currentPageKey ? selection.ids : new Set<string>()),
    [selection, currentPageKey],
  );
  const selectionAnchorRef = useRef<string | null>(null);
  const deleteMutation = useDeleteSection();
  const deleteSectionsMutation = useDeleteSections();
  const restoreDefaultsMutation = useRestoreDefaultSections();
  // The page the Restore dialog was opened on. Back or Forward to another page
  // closes it, so it never describes one page while restoring another.
  const [restorePage, setRestorePage] = useState<string | null>(null);
  if (restorePage !== null && restorePage !== currentPageKey) setRestorePage(null);
  const [resetProfiles, setResetProfiles] = useState(false);
  const [restoreAll, setRestoreAll] = useState(false);
  // The Add row / Edit row dialog: open with no session to add a row.
  const [rowDialog, setRowDialog] = useRowDialog();
  const [highlightId, setHighlightId] = useNewRowHighlight();
  // ⋯ Add to other libraries…: the row being copied.
  const [copyRow, setCopyRow] = useState<HomeRow | null>(null);
  const libraryPages = useMemo(() => libraryPagesOf(adapter.pages), [adapter.pages]);
  const otherLibraryPages = libraryPages.filter((page) => page.id !== activeLibraryId);
  /** The library pages a row on this page fits, this page included. */
  const copyPagesFor = (row: HomeRow) =>
    activeLibraryId === null ? [] : copyTargetPages(row, libraryPages, activeLibraryId);

  const rowIds = useMemo(() => adapter.rows.map((row) => row.id), [adapter.rows]);
  const selectedSections = useMemo(
    () => adapter.sections.filter((section) => selectedSectionIds.has(section.id)),
    [adapter.sections, selectedSectionIds],
  );
  const selectedOnNowIds = useMemo(
    () => rowIds.filter((id) => onNow.isOnNow(id) && selectedSectionIds.has(id)),
    [rowIds, onNow, selectedSectionIds],
  );
  const selectedCount = selectedSections.length + selectedOnNowIds.length;
  const canManageCurrentScope = adapter.canEdit;

  function setSelectedSectionIds(update: (previous: Set<string>) => Set<string>) {
    setSelection((current) => ({
      page: currentPageKey,
      ids: update(current.page === currentPageKey ? current.ids : new Set()),
    }));
  }

  function clearSectionSelection() {
    setSelectedSectionIds(() => new Set());
    selectionAnchorRef.current = null;
  }

  function exitSelectMode() {
    setSelectMode(false);
    clearSectionSelection();
  }

  function selectAllRows(checked: boolean) {
    setSelectedSectionIds(() => new Set(checked ? rowIds : []));
    selectionAnchorRef.current = null;
  }

  async function setSelectedShown(shown: boolean) {
    const ids = [...selectedSections.map((section) => section.id), ...selectedOnNowIds];
    if (ids.length === 0 || ids.length > MAX_SELECTED_ROWS) return;
    try {
      reportShownBatch(t, rowTitle, await adapter.setShownMany(ids, shown), shown);
    } catch (error) {
      toast.error(adminSectionMutationMessage(error, t("web.admin.homeRows.select.changeFailed")));
    }
  }

  function updateSectionSelection(sectionId: string, checked: boolean, extendRange: boolean) {
    const anchorId = extendRange && selectedSectionIds.size > 0 ? selectionAnchorRef.current : null;
    setSelectedSectionIds((previous) =>
      updateCheckboxSelection(previous, rowIds, anchorId, sectionId, checked, extendRange),
    );
    if (anchorId === null || !rowIds.includes(anchorId)) {
      selectionAnchorRef.current = sectionId;
    }
  }

  async function prepareSnapshot(action: () => Promise<void>) {
    setSnapshotLoading(true);
    try {
      await action();
    } catch (error) {
      toast.error(
        error instanceof Error ? error.message : t("web.admin.homeRows.page.loadRowsFailed"),
      );
    } finally {
      setSnapshotLoading(false);
    }
  }

  function sectionFor(row: HomeRow) {
    return adapter.sections.find((section) => section.id === row.id);
  }

  function handleDelete(section: PageSectionConfig) {
    const request = ++snapshotRequest.current;
    void prepareSnapshot(async () => {
      const snapshot = await fetchAdminSectionSnapshot(section.id);
      if (request !== snapshotRequest.current) return;
      deletedRow.current = false;
      setConfirmDeleteSection(snapshot.section);
      setDeleteETag(snapshot.etag);
      setDeleteConflict(false);
    });
  }

  /** Edit row…: reads the row as it is now, then opens it in the row dialog. */
  function openRow(row: HomeRow) {
    if ((!sectionFor(row) && !onNow.isOnNow(row.id)) || !canManageCurrentScope || snapshotLoading)
      return;
    const request = ++snapshotRequest.current;
    void prepareSnapshot(async () => {
      const session = await adapter.openEdit(row.id);
      if (request !== snapshotRequest.current) return;
      setRowDialog({ session });
    });
  }

  function openAddRow() {
    snapshotRequest.current++;
    setRowDialog({ session: null });
  }

  useRowLinks({
    adapter,
    catalog: onNow.catalog(recipeCatalog),
    catalogFailed: recipeCatalogFailed,
    // Whether the page can change is known once the capabilities load (or
    // fail, which locks it); a row being read first finishes, as the buttons wait.
    settled:
      adapter.status === "ready" &&
      (capabilities !== undefined || capabilitiesFailed) &&
      !snapshotLoading,
    onAdd: (seed) => {
      snapshotRequest.current++;
      setRowDialog({ session: null, seed });
    },
    onEdit: openRow,
  });

  function confirmDeleteRow() {
    if (!confirmDeleteSection || !deleteETag) return;
    const id = confirmDeleteSection.id;
    deleteMutation.mutate(
      { id, etag: deleteETag },
      {
        onSuccess: () => {
          deletedRow.current = true;
          focus.afterRemoval(id);
          setConfirmDeleteSection(null);
        },
        onError: (error) => {
          setDeleteConflict(error instanceof V2ProblemError && error.status === 412);
          toast.error(
            error instanceof Error ? error.message : t("web.admin.homeRows.delete.failed"),
          );
        },
      },
    );
  }

  function prepareBulkDelete() {
    const ids = selectedSections.map((section) => section.id);
    if (selectedCount === 0 || selectedCount > MAX_SELECTED_ROWS) return;
    const onNowIds = selectedOnNowIds;
    const request = ++snapshotRequest.current;
    void prepareSnapshot(async () => {
      const targets = ids.length > 0 ? await fetchAdminSectionDeleteTargets(ids) : [];
      setDeleteOnNowIds(onNowIds);
      if (request !== snapshotRequest.current) return;
      setDeleteTargets(targets);
      setConfirmDeleteSelected(true);
    });
  }

  function openRestore() {
    const request = ++snapshotRequest.current;
    void prepareSnapshot(async () => {
      const libraryId = activeLibraryId ?? undefined;
      const snapshot = await fetchAdminSections(scope, libraryId);
      if (request !== snapshotRequest.current) return;
      setRestoreSnapshot({ ...snapshot, scope, libraryId });
      setRestoreConflict(false);
      // A new dialog starts with both switches off.
      setResetProfiles(false);
      setRestoreAll(false);
      setRestorePage(currentPageKey);
    });
  }

  function closeRestore() {
    snapshotRequest.current++;
    setRestorePage(null);
  }

  function confirmRestore() {
    if (!restoreSnapshot) return;
    const alsoPages = restoreAll ? otherLibraryPages : [];
    restoreDefaultsMutation.mutate(
      {
        scope: restoreSnapshot.scope,
        library_id: restoreSnapshot.libraryId,
        etag: restoreSnapshot.etag,
        reset_profiles: Boolean(capabilities?.reset_profiles && resetProfiles),
        alsoLibraryIds: alsoPages.map((page) => page.id),
      },
      {
        onSuccess: (failures) => {
          reportRestore(t, adapter.page, currentPageLabel, alsoPages, failures);
          setRestorePage(null);
        },
        onError: (error) => {
          const stale = error instanceof V2ProblemError && error.status === 412;
          setRestoreConflict(stale);
          if (!stale)
            toast.error(adminSectionMutationMessage(error, t("web.admin.homeRows.restore.failed")));
        },
      },
    );
  }

  // What Restore replaces, as of the version the dialog read.
  const restoreSections = restoreSnapshot?.sections ?? [];
  const restoreCollectionTitles = restoreSections
    .filter(
      (section) => section.section_type === "collection" || holdsCollections(section.section_type),
    )
    .map((section) => section.title);

  const moreItems: PageMoreMenuItem[] = [
    {
      key: "select",
      label: t("web.admin.homeRows.more.select"),
      help: t("web.admin.homeRows.more.selectHelp"),
      icon: SquareCheckBig,
      // Focus moves to Select all once select mode opens.
      returnFocus: false,
      disabled: !canManageCurrentScope || selectMode || adapter.rows.length === 0,
      onSelect: () => setSelectMode(true),
    },
    {
      key: "restore",
      label: t("web.admin.homeRows.more.restore"),
      help: t("web.admin.homeRows.more.restoreHelp"),
      icon: RotateCcw,
      // The restore itself is an admin row write, so `pending` covers it.
      disabled: !canManageCurrentScope || snapshotLoading || adapter.pending,
      onSelect: openRestore,
    },
  ];

  function rowMenuItems(row: HomeRow, shared: SharedRowMenuItems): ActionMenuItem[] {
    const section = sectionFor(row);
    const onNowRow = onNow.isOnNow(row.id);
    const busy = !canManageCurrentScope || snapshotLoading || (!section && !onNowRow);
    return [
      {
        key: "edit",
        label: t("web.admin.homeRows.rowMenu.edit"),
        icon: Pencil,
        disabled: busy,
        onSelect: () => openRow(row),
      },
      {
        key: "hero",
        label: row.hero
          ? t("web.admin.homeRows.rowMenu.stopUsingAsHero")
          : t("web.admin.homeRows.rowMenu.useAsHero"),
        icon: row.hero ? StarOff : Star,
        // A row of collections has no title to show as the hero.
        disabled: !canManageCurrentScope || (!row.hero && !canBeHero(row.sectionType)),
        onSelect: () => void adapter.setHero(row.id, !row.hero),
      },
      shared.moveToTop,
      shared.moveToBottom,
      ...(adapter.capabilities.libraryCopies &&
      canCopyToLibraries(row) &&
      copyPagesFor(row).length > 1
        ? [
            {
              key: "copy",
              label: t("web.admin.homeRows.rowMenu.addToOtherLibraries"),
              icon: Copy,
              disabled: busy || adapter.pending,
              onSelect: () => setCopyRow(row),
            },
          ]
        : []),
      {
        key: "delete",
        label: t("web.admin.homeRows.rowMenu.delete"),
        icon: Trash2,
        destructive: true,
        group: true,
        disabled: busy,
        onSelect: () => (onNowRow ? askDeleteOnNow(row) : section && handleDelete(section)),
      },
    ];
  }

  const deleteProgressLabel = t("web.admin.homeRows.delete.progress", {
    done: deleteSectionsMutation.progress?.completed ?? 0,
    total: deleteSectionsMutation.progress?.total ?? deleteTargets.length,
  });
  const bulkBusy =
    !canManageCurrentScope ||
    adapter.pending ||
    snapshotLoading ||
    deleteSectionsMutation.isPending;

  async function handleDeleteCapturedSections() {
    if (deleteOnNowIds.length > 0) {
      try {
        await deleteOnNow(deleteOnNowIds);
      } catch {
        // The failure is shown; the sections are not deleted without the rest.
        return;
      }
      setDeleteOnNowIds([]);
    }
    if (deleteTargets.length === 0) {
      setSelectedSectionIds(() => new Set());
      setConfirmDeleteSelected(false);
      return;
    }
    deleteSectionsMutation.mutate(deleteTargets, {
      onSuccess: (result) => {
        setSelectedSectionIds(() => new Set(result.failedIds));
        setConfirmDeleteSelected(false);
      },
    });
  }

  function askDeleteOnNow(row: HomeRow) {
    deletedRow.current = false;
    setDeletingOnNow(row);
  }

  function confirmDeleteOnNow() {
    if (!deletingOnNow) return;
    const id = deletingOnNow.id;
    setDeletingOnNowBusy(true);
    deleteOnNow([id])
      .then(() => {
        deletedRow.current = true;
        focus.afterRemoval(id);
        setDeletingOnNow(null);
      })
      .catch(() => undefined)
      .finally(() => setDeletingOnNowBusy(false));
  }

  return (
    <div
      aria-busy={deleteSectionsMutation.isPending}
      inert={deleteSectionsMutation.isPending ? true : undefined}
    >
      <HomeRowsPage
        adapter={adapter}
        title={t("web.admin.homeRows.page.title")}
        subtitle={t("web.admin.homeRows.page.subtitle")}
        focus={focus}
        collection={(id) =>
          // Unknown until the list loads; after that, a missing id is a deleted collection.
          collectionsData ? (collectionSummaries.get(id) ?? null) : undefined
        }
        onOpenRow={openRow}
        highlightRowId={highlightId}
        rowMenuItems={rowMenuItems}
        moreItems={moreItems}
        addRow={{ onClick: openAddRow, disabled: !canManageCurrentScope || snapshotLoading }}
        selection={
          selectMode
            ? {
                selectedIds: selectedSectionIds,
                onChange: updateSectionSelection,
                onSelectAll: selectAllRows,
                onExit: exitSelectMode,
                label: (row) => t("web.admin.homeRows.select.rowLabel", { title: rowTitle(row) }),
                bar: (
                  <SelectModeBar
                    count={selectedCount}
                    busy={bulkBusy}
                    onTurnOn={() => void setSelectedShown(true)}
                    onTurnOff={() => void setSelectedShown(false)}
                    onDelete={prepareBulkDelete}
                  />
                ),
              }
            : undefined
        }
        notices={
          <>
            {snapshotLoading ? (
              <p role="status" className="text-muted-foreground text-sm">
                {t("web.admin.homeRows.page.loadingRows")}
              </p>
            ) : null}
            {onNowFailed ? (
              // The On Now rows could not be read: said, not left out of the list unremarked.
              <div
                role="alert"
                className="border-warning/40 bg-warning/10 flex flex-wrap items-center gap-3 rounded-2xl border px-4 py-3 text-sm"
              >
                <p className="min-w-0 flex-1">{t("web.admin.homeRows.page.loadRowsFailed")}</p>
                <Button size="sm" variant="outline" onClick={retryOnNow}>
                  {t("common.retry")}
                </Button>
              </div>
            ) : null}
          </>
        }
      >
        <AdminNextUpDefaultsCard />
        <DeleteRowDialog
          rowTitle={confirmDeleteSection ? sectionTitle(confirmDeleteSection) : ""}
          pageLabel={currentPageLabel}
          open={confirmDeleteSection !== null}
          conflict={deleteConflict}
          busy={deleteMutation.isPending}
          canConfirm={Boolean(deleteETag) && !snapshotLoading}
          onConfirm={confirmDeleteRow}
          onReload={() => {
            if (confirmDeleteSection) handleDelete(confirmDeleteSection);
          }}
          onOpenChange={(open) => {
            if (!open) {
              snapshotRequest.current++;
              setConfirmDeleteSection(null);
            }
          }}
          onCloseAutoFocus={(event) => {
            // After a delete the row's menu is about to go; focus moves to its
            // neighbour once the list refetches.
            if (deletedRow.current) event.preventDefault();
          }}
        />
        <DeleteRowDialog
          rowTitle={deletingOnNow ? rowTitle(deletingOnNow) : ""}
          pageLabel={currentPageLabel}
          open={deletingOnNow !== null}
          conflict={false}
          busy={deletingOnNowBusy}
          canConfirm
          onConfirm={confirmDeleteOnNow}
          onReload={() => undefined}
          onOpenChange={(open) => {
            if (!open) setDeletingOnNow(null);
          }}
          onCloseAutoFocus={(event) => {
            if (deletedRow.current) event.preventDefault();
          }}
        />
        <DeleteRowsDialog
          count={deleteTargets.length + deleteOnNowIds.length}
          pageLabel={currentPageLabel}
          open={confirmDeleteSelected}
          busy={deleteSectionsMutation.isPending}
          progress={deleteProgressLabel}
          onConfirm={() => void handleDeleteCapturedSections()}
          onOpenChange={(open) => {
            if (!open) setConfirmDeleteSelected(false);
          }}
        />
        <RestoreDialog
          open={restorePage !== null}
          page={adapter.page}
          pageLabel={currentPageLabel}
          otherLibraryLabels={otherLibraryPages.map((page) => page.label)}
          rowCount={restoreSections.length}
          collectionRowTitles={restoreCollectionTitles}
          hasOnNowRows={rowIds.some(onNow.isOnNow)}
          restoreAll={restoreAll}
          onRestoreAllChange={setRestoreAll}
          resetSupported={Boolean(capabilities?.reset_profiles)}
          resetProfiles={resetProfiles}
          onResetProfilesChange={setResetProfiles}
          conflict={restoreConflict}
          busy={restoreDefaultsMutation.isPending || snapshotLoading}
          canConfirm={restoreSnapshot !== null}
          onConfirm={confirmRestore}
          onReload={() => void adapter.reload().finally(openRestore)}
          onOpenChange={(open) => {
            if (!open) closeRestore();
          }}
        />

        {copyRow && activeLibraryId !== null ? (
          <AddToOtherLibrariesDialog
            row={copyRow}
            pages={copyPagesFor(copyRow)}
            currentId={activeLibraryId}
            onCopy={(ids) => adapter.copyToLibraries(copyRow.id, ids)}
            onClose={() => {
              focus.returnToMenu(copyRow.id);
              setCopyRow(null);
            }}
          />
        ) : null}
        {rowDialog ? (
          <AddRowDialog
            key={rowDialog.key}
            adapter={adapter}
            catalog={onNow.catalog(recipeCatalog)}
            catalogFailed={recipeCatalogFailed}
            libraries={librariesList}
            session={rowDialog.session}
            initialSeed={rowDialog.seed}
            onClose={() => setRowDialog(null)}
            onSaved={(newIds) =>
              rowDialog.seed?.onAdded
                ? rowDialog.seed.onAdded(newIds)
                : setHighlightId(newIds[0] ?? null)
            }
            onDelete={(session) => {
              setRowDialog(null);
              if (onNow.isOnNow(session.row.id)) {
                askDeleteOnNow(session.row);
                return;
              }
              const section = sectionFor(session.row);
              if (section) handleDelete(section);
            }}
          />
        ) : null}
      </HomeRowsPage>
    </div>
  );
}
