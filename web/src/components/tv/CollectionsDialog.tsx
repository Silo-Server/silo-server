import { useId } from "react";
import { toast } from "sonner";
import { v2ErrorText } from "@/api/v2/request";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { useSetTVCollectionHidden, useTVCollections } from "@/hooks/queries/tv";
import { useT } from "@/i18n";

interface CollectionsDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** Called after a collection was hidden, so a filter on it can be dropped. */
  onHidden?: (collectionId: string) => void;
}

/**
 * Every collection the profile is offered, the ones it hid included, each
 * with a switch that shows or hides it. Hiding is the profile's own mark: it
 * changes what its lists show and nothing it may watch.
 */
export function CollectionsDialog({ open, onOpenChange, onHidden }: CollectionsDialogProps) {
  const t = useT();
  const baseId = useId();
  const collections = useTVCollections({ includeHidden: true, enabled: open });
  const setHidden = useSetTVCollectionHidden();

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("web.tv.collections.title")}</DialogTitle>
          <DialogDescription>{t("web.tv.collections.description")}</DialogDescription>
        </DialogHeader>
        {collections.isPending ? (
          <div className="space-y-3" aria-busy="true">
            <Skeleton className="h-10 w-full" />
            <Skeleton className="h-10 w-full" />
          </div>
        ) : collections.isError ? (
          <p role="alert" className="text-muted-foreground text-sm">
            {v2ErrorText(collections.error, t("web.tv.collections.loadFailed"))}
          </p>
        ) : collections.data.length === 0 ? (
          <p className="text-muted-foreground text-sm">{t("web.tv.collections.empty")}</p>
        ) : (
          <ul className="list-none divide-y">
            {collections.data.map((collection) => {
              const labelId = `${baseId}-${collection.id}`;
              return (
                <li key={collection.id} className="flex items-center justify-between gap-4 py-3">
                  <div className="min-w-0">
                    <p id={labelId} dir="auto" className="text-sm font-medium wrap-anywhere">
                      {collection.name}
                    </p>
                    <p className="text-muted-foreground text-xs">
                      {collection.hidden
                        ? t("web.tv.collections.hidden")
                        : t("web.tv.guide.channelCount", { count: collection.channel_count })}
                    </p>
                  </div>
                  <Switch
                    className="data-[state=unchecked]:bg-muted-foreground/40 data-[state=checked]:bg-blue-600 [&_[data-slot=switch-thumb]]:bg-white"
                    aria-labelledby={labelId}
                    checked={!collection.hidden}
                    // One write at a time: a second toggle would take over the
                    // first one's error handling.
                    disabled={setHidden.isPending}
                    onCheckedChange={(shown) =>
                      setHidden.mutate(
                        { collectionId: collection.id, hidden: !shown },
                        {
                          onSuccess: () => {
                            if (!shown) onHidden?.(collection.id);
                          },
                          onError: (error) =>
                            toast.error(v2ErrorText(error, t("web.tv.collections.saveFailed"))),
                        },
                      )
                    }
                  />
                </li>
              );
            })}
          </ul>
        )}
      </DialogContent>
    </Dialog>
  );
}
