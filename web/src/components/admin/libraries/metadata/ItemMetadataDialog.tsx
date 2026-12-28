// The Metadata Manager's editor for one movie or series, over the current page:
// what Edit Metadata opens on the item page and in a movie or series card's
// menu. A season or episode page opens its series' Seasons & episodes tab on
// that season, and on an episode, that episode's editor too.
import { useState } from "react";
import { XIcon } from "lucide-react";
import type { ItemDetail } from "@/api/types";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { FloatingSaveBarSlot } from "@/components/FloatingSaveBar";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogTitle,
} from "@/components/ui/dialog";
import { useHasUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT } from "@/i18n";
import { episodeName } from "@/lib/episodeCardLabels";
import { ItemWorkspace } from "./ItemWorkspace";

export interface ItemMetadataDialogProps {
  /** A movie, series, season or episode. */
  item: ItemDetail;
  libraryId?: number;
  onClose: () => void;
}

export default function ItemMetadataDialog({ item, libraryId, onClose }: ItemMetadataDialogProps) {
  const nested = item.type === "season" || item.type === "episode";
  const seriesId = nested ? item.series_id : item.content_id;
  const t = useT();
  const hasUnsavedChanges = useHasUnsavedChanges();
  const [confirmClose, setConfirmClose] = useState(false);

  const requestClose = () => {
    if (hasUnsavedChanges) setConfirmClose(true);
    else onClose();
  };

  return (
    <>
      <Dialog
        open
        onOpenChange={(next) => {
          if (next) return;
          requestClose();
        }}
      >
        <DialogContent
          showCloseButton={false}
          className="flex h-[calc(100dvh-1rem)] max-h-[calc(100dvh-1rem)] max-w-[calc(100%-1rem)] flex-col gap-0 overflow-hidden p-0 sm:h-[min(92dvh,940px)] sm:max-h-[92dvh] sm:max-w-[calc(100%-2.5rem)] lg:max-w-5xl xl:max-w-6xl"
        >
          <DialogTitle className="sr-only">
            {t("web.item.dialog.editMetadataTitle", {
              title: episodeName(t, item.episode_number, item.title),
            })}
          </DialogTitle>
          <DialogDescription className="sr-only">
            {t("web.admin.metadata.page.subtitle")}
          </DialogDescription>
          <FloatingSaveBarSlot
            variant="docked"
            idleFooter={
              <div className="flex items-center justify-end gap-2 px-4 py-2.5 sm:px-6">
                <Button variant="outline" size="sm" onClick={requestClose}>
                  {t("common.done")}
                </Button>
              </div>
            }
          >
            {seriesId && (
              <ItemWorkspace
                id={seriesId}
                libraryId={libraryId}
                closeButton={
                  <DialogClose asChild>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      aria-label={t("web.ui.close")}
                      className="text-muted-foreground hover:text-foreground"
                    >
                      <XIcon className="size-4" />
                    </Button>
                  </DialogClose>
                }
                initialSeason={nested ? (item.season_number ?? undefined) : undefined}
                initialEpisodeId={item.type === "episode" ? item.content_id : undefined}
              />
            )}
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
