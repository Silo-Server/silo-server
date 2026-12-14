import { useState } from "react";

import type {
  CreateMediaRequestInput,
  RequestOptionOffer,
  RequestSelection,
  RequestVersionOffer,
} from "@/api/types";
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
import { useServerText, useT } from "@/i18n";
import { formatSeasonList, formatRequestDisplayState } from "@/lib/mediaRequests";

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
  const text = useServerText();
  const versionLabel = useVersionLabel();
  const create = useRequestDialogSubmit();
  const cancel = useCancelMediaRequest("selection");
  const toggle = useToggleRequestFollow();
  const [confirm, setConfirm] = useState<RequestSelection>();
  const [series, setSeries] = useState<RequestVersionOffer>();
  const [stale, setStale] = useState(false);
  const busy = refreshing || create.isPending || cancel.isPending || toggle.isPending;
  function summary(selection: RequestSelection) {
    const name =
      selection.version === "automatic"
        ? text("web.requests.selections.automatic", undefined, "Automatic")
        : versionLabel(selection.version);
    return selection.seasons?.length
      ? name + SEPARATOR + formatSeasonList(selection.seasons)
      : name;
  }
  if (series)
    return (
      <RequestSeasonsDialog
        open
        initialVersion={series.version}
        availableSeasons={series.available_seasons}
        tmdbID={title.tmdb_id}
        title={title.title}
        onOpenChange={(open) => {
          if (!open) close();
        }}
      />
    );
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
        {offer.selections?.length ? (
          <ul className="divide-y rounded-lg border">
            {offer.selections.map((selection) => {
              const state =
                selection.status === "pending" || selection.status === "approved"
                  ? selection.status
                  : "processing";
              return (
                <li
                  key={selection.id}
                  className="flex flex-wrap items-center justify-between gap-2 p-3 text-sm"
                >
                  <div>
                    <p className="font-medium">{summary(selection)}</p>
                    <p className="text-muted-foreground text-xs">
                      {selection.requested_by_viewer
                        ? text("web.requests.selections.yours", undefined, "Your request") +
                          SEPARATOR
                        : null}
                      {formatRequestDisplayState(state)}
                    </p>
                  </div>
                  {selection.requested_by_viewer ? (
                    selection.can_cancel && (
                      <Button
                        variant="outline"
                        size="sm"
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
        {offer.versions?.length ? (
          <div className="-mx-3 -mb-3">
            <RequestVersionDropdown
              busy={busy}
              onSeasons={
                title.media_type === "series"
                  ? (version) => setSeries(offer.versions?.find((v) => v.version === version))
                  : undefined
              }
              prompt={{
                title: title.title,
                chooseVersion: true,
                offer,
                stale,
                submit: async (chosen) => {
                  if (!chosen?.intent || busy) return;
                  create.mutate(
                    { ...title, ...chosen },
                    {
                      onSuccess: close,
                      onError: (error) => {
                        if (optionsChanged(error)) {
                          setStale(true);
                          void refresh();
                        }
                      },
                    },
                  );
                },
              }}
            />
          </div>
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
      </DialogContent>
    </Dialog>
  );
}
