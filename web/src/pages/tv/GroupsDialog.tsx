import type { TVGroup } from "@/api/v2/tv";
import { GroupPicker, type PickerCollection } from "@/components/tv/GroupPicker";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { useT } from "@/i18n";

/**
 * The profile's collections and the lineup's groups in a dialog, for the
 * Live TV page: the one control for both. Pick one, or every channel, and it
 * closes.
 */
export function GroupsDialog({
  open,
  onOpenChange,
  groups,
  value,
  onChoose,
  collections,
  collection,
  onChooseCollection,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  groups: readonly TVGroup[];
  value: string | null;
  onChoose: (group: string | null) => void;
  collections: readonly PickerCollection[];
  /** The collection chosen now, if any. */
  collection: string | null;
  onChooseCollection: (id: string) => void;
}) {
  const t = useT();
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        // The title says it all: there is nothing more to describe.
        aria-describedby={undefined}
        // Focus goes back to the groups control as it is now: the chip that opened
        // the dialog is gone once its group is taken off.
        onCloseAutoFocus={(event) => {
          const control = document.querySelector<HTMLElement>("[data-groups-control]");
          if (!control) return;
          event.preventDefault();
          control.focus();
        }}
        className="flex h-[min(34rem,85dvh)] flex-col gap-3 sm:max-w-md"
      >
        <DialogHeader>
          <DialogTitle>
            {t(groups.length ? "web.tv.picker.title" : "web.tv.picker.collections")}
          </DialogTitle>
        </DialogHeader>
        <GroupPicker
          groups={groups}
          value={value}
          onChoose={(group) => {
            onChoose(group);
            onOpenChange(false);
          }}
          collections={{
            items: collections,
            value: collection,
            onChoose: (id) => {
              onChooseCollection(id);
              onOpenChange(false);
            },
          }}
          className="min-h-0 flex-1"
        />
      </DialogContent>
    </Dialog>
  );
}
