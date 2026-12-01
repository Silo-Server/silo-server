// The Metadata Manager's editor for one movie or series, over the title's own
// page: what the item page's Edit Metadata opens. A season or episode page
// opens its series' editor on that season, and on an episode, its editor too.
import { useState } from "react";
import type { ItemDetail } from "@/api/types";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { FloatingSaveBarSlot } from "@/components/FloatingSaveBar";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { Dialog, DialogContent, DialogDescription, DialogTitle } from "@/components/ui/dialog";
import { useHasUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT } from "@/i18n";
import { ItemWorkspace } from "./ItemWorkspace";

export interface ItemMetadataDialogProps {
  /** A movie, series, season or episode. */
  item: ItemDetail;
  onClose: () => void;
}

export default function ItemMetadataDialog({ item, onClose }: ItemMetadataDialogProps) {
  const nested = item.type === "season" || item.type === "episode";
  const seriesId = nested ? item.series_id : item.content_id;
  const t = useT();
  const hasUnsavedChanges = useHasUnsavedChanges();
  const [confirmClose, setConfirmClose] = useState(false);

  return (
    <>
      <Dialog
        open
        onOpenChange={(next) => {
          if (next) return;
          if (hasUnsavedChanges) setConfirmClose(true);
          else onClose();
        }}
      >
        {/* The content box is transformed, so the save bars' fixed stack sits
            at its bottom corner; the body scrolls inside it. */}
        <DialogContent className="flex h-[min(92dvh,960px)] flex-col gap-0 overflow-hidden p-0 sm:max-w-5xl">
          <DialogTitle className="sr-only">
            {t("web.item.dialog.editMetadataTitle", { title: item.title })}
          </DialogTitle>
          <DialogDescription className="sr-only">
            {t("web.admin.metadata.page.subtitle")}
          </DialogDescription>
          <FloatingSaveBarSlot>
            {/* The top gutter keeps the dialog's close button clear of the artwork. */}
            <div className="min-h-0 flex-1 overflow-y-auto p-4 pt-11 pb-32 sm:p-6 sm:pt-11 sm:pb-32">
              {seriesId && (
                <ItemWorkspace
                  id={seriesId}
                  inDialog
                  initialSeason={nested ? (item.season_number ?? undefined) : undefined}
                  openSeasonEditor={item.type === "season"}
                  initialEpisodeId={item.type === "episode" ? item.content_id : undefined}
                />
              )}
            </div>
          </FloatingSaveBarSlot>
        </DialogContent>
      </Dialog>
      {/* Leaving the page while the dialog holds unsaved edits asks first. */}
      <UnsavedChangesGuard />
      <ConfirmDialog
        open={confirmClose}
        onOpenChange={setConfirmClose}
        title={t("web.shell.unsavedChanges.title")}
        description={t("web.shell.unsavedChanges.description")}
        confirmLabel={t("web.shell.unsavedChanges.discard")}
        variant="destructive"
        onConfirm={() => {
          setConfirmClose(false);
          onClose();
        }}
      />
    </>
  );
}
