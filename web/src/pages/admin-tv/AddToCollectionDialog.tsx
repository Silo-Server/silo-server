import { useId, useState, type FormEvent } from "react";
import { Plus } from "lucide-react";

import {
  captureAdminTvAuthority,
  getAdminTvCollection,
  isTvEditConflict,
  replaceAdminTvCollectionChannels,
  TV_CHANNEL_IDS_LIMIT,
  type AdminTvCollection,
} from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useAdminTvCollections, useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { applySetChange } from "./channelSave";
import { counted } from "./live/liveText";
import { NewCollectionFields } from "./NewCollectionFields";
import { useSingleFlight } from "./useGuardedEditor";
import { useNewCollection } from "./useNewCollection";

/**
 * Adds the chosen channels to one TV collection, or to a new one made here,
 * so that what is chosen is not lost to go and make it. The collection's list
 * is written whole, so it is read again first and the channels are added to
 * what it holds then; a write that finds it changed meanwhile is done once more.
 */
export function AddToCollectionDialog({
  channelIds,
  onClose,
  onAdded,
}: {
  channelIds: string[];
  onClose: () => void;
  onAdded: (collection: AdminTvCollection, added: number) => void;
}) {
  const t = useT();
  const collections = useAdminTvCollections();
  const invalidate = useInvalidateAdminTv();
  const [collectionId, setCollectionId] = useState("");
  // Made here, but the channels could not be added: it is chosen for another
  // try, so that a second press does not make a second collection.
  const [made, setMade] = useState<AdminTvCollection | null>(null);
  const [wantsNew, setWantsNew] = useState(false);
  const draft = useNewCollection();
  const [error, setError] = useState("");
  const adding = useSingleFlight();
  const selectId = useId();

  const listed = collections.data;
  const offered =
    made && !listed?.some((collection) => collection.id === made.id)
      ? [...(listed ?? []), made]
      : listed;
  // With none to choose from, a new one is all there is to ask for.
  const noneToChoose = offered?.length === 0;
  const creating = wantsNew || noneToChoose;

  async function addTo(id: string, authority: ReturnType<typeof captureAdminTvAuthority>) {
    try {
      for (let attempt = 0; ; attempt++) {
        const now = await getAdminTvCollection(id, authority);
        const next = applySetChange(now.value.channel_ids, { add: channelIds, remove: [] });
        if (next.length > TV_CHANNEL_IDS_LIMIT) {
          setError(
            t("web.admin.tv.collections.channelLimit", {
              limit: formatCount(TV_CHANNEL_IDS_LIMIT),
            }),
          );
          return;
        }
        const added = next.length - now.value.channel_ids.length;
        if (added === 0) return onAdded(now.value, 0);
        try {
          const written = await replaceAdminTvCollectionChannels(now, next);
          return onAdded(written.value, added);
        } catch (err) {
          if (!isTvEditConflict(err) || attempt >= 1) throw err;
        }
      }
    } catch (err) {
      setError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
    }
  }

  function submit(event: FormEvent) {
    event.preventDefault();
    void adding.run(async () => {
      setError("");
      const authority = captureAdminTvAuthority();
      if (!creating) return addTo(collectionId, authority);
      const collection = await draft.create(authority);
      if (!collection) return;
      setMade(collection);
      setCollectionId(collection.id);
      setWantsNew(false);
      void invalidate();
      await addTo(collection.id, authority);
    });
  }

  return (
    <Dialog open onOpenChange={(open) => (open || adding.running.current ? undefined : onClose())}>
      <DialogContent className={cn("sm:max-w-md", TOUCH_TARGETS)}>
        <DialogHeader>
          <DialogTitle>
            {t("web.admin.tv.live.collect.title", counted(channelIds.length))}
          </DialogTitle>
          <DialogDescription className={creating ? "sr-only" : undefined}>
            {t("web.admin.tv.live.collect.description")}
          </DialogDescription>
        </DialogHeader>
        <form className="space-y-4" onSubmit={submit} noValidate>
          {collections.isError && !creating ? (
            <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
              {t("web.admin.tv.collections.loadFailed")}
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => void collections.refetch()}
              >
                {t("common.retry")}
              </Button>
            </div>
          ) : creating ? (
            <NewCollectionFields draft={draft} disabled={adding.pending} />
          ) : (
            <div className="space-y-1.5">
              <Label htmlFor={selectId}>{t("web.admin.tv.live.collect.collection")}</Label>
              <Select
                value={collectionId}
                onValueChange={(id) => {
                  setError("");
                  setCollectionId(id);
                }}
                disabled={adding.pending}
              >
                <SelectTrigger id={selectId} className="w-full">
                  <SelectValue placeholder={t("web.admin.tv.live.collect.pick")} />
                </SelectTrigger>
                <SelectContent>
                  {(offered ?? []).map((collection) => (
                    <SelectItem key={collection.id} value={collection.id}>
                      {collection.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          )}
          {error ? (
            <p role="alert" className="text-destructive text-sm">
              {error}
            </p>
          ) : null}
          <DialogFooter>
            {noneToChoose ? null : (
              <Button
                type="button"
                variant="ghost"
                className="sm:me-auto"
                disabled={adding.pending}
                onClick={() => {
                  setError("");
                  draft.setError("");
                  setWantsNew(!creating);
                }}
              >
                {creating ? (
                  t("common.back")
                ) : (
                  <>
                    <Plus aria-hidden="true" />
                    {t("web.admin.tv.collections.new")}
                  </>
                )}
              </Button>
            )}
            <Button type="button" variant="outline" disabled={adding.pending} onClick={onClose}>
              {t("common.cancel")}
            </Button>
            <Button type="submit" disabled={adding.pending || (!creating && !collectionId)}>
              {adding.pending
                ? t("web.ui.saving")
                : creating
                  ? t("web.admin.tv.collections.create.submit")
                  : t("web.admin.tv.live.collect.submit")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
