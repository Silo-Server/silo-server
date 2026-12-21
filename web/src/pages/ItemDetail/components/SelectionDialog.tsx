import { useId, useState } from "react";

import type { CreateMediaRequestInput, RequestOptionOffer, RequestSelection } from "@/api/types";
import { CancelRequestDialog } from "@/components/CancelRequestDialog";
import { RequestSeasonsDialog } from "@/components/RequestSeasonsDialog";
import { RequestVersionDropdown } from "@/components/RequestVersionDropdown";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  DialogDescription,
} from "@/components/ui/dialog";
import {
  useCancelMediaRequest,
  useRequestDialogSubmit,
  useToggleRequestFollow,
} from "@/hooks/queries/useRequests";
import { optionsChanged } from "@/hooks/useRequestOptionPrompt";
import { useVersionLabel } from "@/hooks/useVersionLabel";
import { useT } from "@/i18n";
import { formatSeasonList, formatRequestDisplayState } from "@/lib/mediaRequests";
import { requestChoices } from "@/lib/requestOptions";

export type Title = Pick<CreateMediaRequestInput, "tmdb_id" | "media_type" | "title" | "year">;

const SEPARATOR = " · ";
export function SelectionDialog({
  title,
  label,
  offer,
  refreshing,
  refresh,
  close,
}: {
  title: Title;
  label: string;
  offer: RequestOptionOffer;
  refreshing: boolean;
  refresh: () => unknown;
  close: () => void;
}) {
  const t = useT();
  const selectionID = useId();
  const versionLabel = useVersionLabel();
  const create = useRequestDialogSubmit();
  const cancel = useCancelMediaRequest("selection");
  const toggle = useToggleRequestFollow();
  const [confirm, setConfirm] = useState<RequestSelection>();
  // A refetch can reuse an identical cached offer. Reset the picker even in
  // that case so the viewer must confirm a fresh choice after rejection.
  const [revisions, setRevisions] = useState(0);
  const versions = requestChoices(offer);
  const busy = refreshing || create.isPending || cancel.isPending || toggle.isPending;
  function summary(selection: RequestSelection) {
    const name =
      selection.result_labels?.join(" + ") ||
      (selection.version === "automatic"
        ? t("web.requests.selections.automatic")
        : versionLabel(selection.version));
    return selection.seasons?.length
      ? name + SEPARATOR + formatSeasonList(selection.seasons)
      : name;
  }
  const existing = (
    <>
      {offer.selections?.length ? (
        <ul className="divide-y rounded-lg border">
          {offer.selections.map((selection) => {
            const summaryID = `${selectionID}-${selection.id}`;
            const state =
              selection.status === "pending" || selection.status === "approved"
                ? selection.status
                : "processing";
            return (
              <li
                key={selection.id}
                className="flex flex-wrap items-center justify-between gap-2 p-3 text-sm"
              >
                <div className="min-w-0">
                  <p id={summaryID} className="font-medium wrap-anywhere">
                    {summary(selection)}
                  </p>
                  <p className="text-muted-foreground text-xs">
                    {selection.requested_by_viewer
                      ? t("web.requests.selections.yours") + SEPARATOR
                      : null}
                    {formatRequestDisplayState(state)}
                  </p>
                </div>
                {selection.requested_by_viewer ? (
                  selection.can_cancel && (
                    <Button
                      variant="outline"
                      size="sm"
                      aria-describedby={summaryID}
                      disabled={busy}
                      onClick={() => setConfirm(selection)}
                    >
                      {t("web.detail.request.cancelRequest")}
                    </Button>
                  )
                ) : (
                  <Button
                    variant="outline"
                    size="sm"
                    aria-describedby={summaryID}
                    disabled={busy}
                    aria-pressed={selection.following}
                    onClick={() =>
                      toggle.mutate({ id: selection.id, follow: !selection.following })
                    }
                  >
                    {selection.following
                      ? t("web.detail.request.stopNotifying")
                      : t("web.detail.request.notifyWhenAvailable")}
                  </Button>
                )}
              </li>
            );
          })}
        </ul>
      ) : null}
      {confirm && (
        <CancelRequestDialog
          open
          title={title.title + SEPARATOR + summary(confirm)}
          onOpenChange={(open) => {
            if (!open) setConfirm(undefined);
          }}
          onConfirm={() => cancel.mutate(confirm.id, { onSettled: () => setConfirm(undefined) })}
          isPending={cancel.isPending}
        />
      )}
    </>
  );
  if (title.media_type === "series" && versions.length) {
    return (
      <RequestSeasonsDialog
        open
        upgrade={{ versions, busy, refresh }}
        tmdbID={title.tmdb_id}
        title={title.title}
        onOpenChange={(open) => {
          if (!open) close();
        }}
      >
        {existing}
      </RequestSeasonsDialog>
    );
  }
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) close();
      }}
    >
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{label}</DialogTitle>
          <DialogDescription>{title.title}</DialogDescription>
        </DialogHeader>
        {existing}
        {versions.length ? (
          <RequestVersionDropdown
            key={revisions}
            inDialog
            busy={busy}
            prompt={{
              title: title.title,
              chooseVersion: true,
              offer,
              stale: revisions > 0,
              submit: async (chosen) => {
                if ((!chosen?.intent && !chosen?.result_intent) || busy) return;
                create.mutate(
                  { ...title, ...chosen },
                  {
                    onSuccess: close,
                    onError: (error) => {
                      if (optionsChanged(error)) {
                        setRevisions((value) => value + 1);
                        void refresh();
                      }
                    },
                  },
                );
              },
            }}
          />
        ) : null}
      </DialogContent>
    </Dialog>
  );
}
