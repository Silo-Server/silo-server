import { useState } from "react";
import { AlertCircle, Trash2 } from "lucide-react";

import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import {
  useAdminCustomOverlays,
  useDeleteCustomOverlay,
  useUpdateCustomOverlay,
  type AdminCustomOverlay,
} from "@/hooks/queries/admin/customOverlays";
import { useT, type Translate } from "@/i18n";
import { POSITION_OPTIONS, type OverlayPosition } from "@/lib/overlays";

function sourceSummary(t: Translate, overlay: AdminCustomOverlay): string {
  if (overlay.source === "items") {
    return overlay.managed_by
      ? t("web.admin.settings.appearance.customOverlays.source.apiManaged", {
          tool: overlay.managed_by,
        })
      : t("web.admin.settings.appearance.customOverlays.source.apiItems");
  }
  return t("web.admin.settings.appearance.customOverlays.source.collection");
}

function overlayStatusError(t: Translate, overlay: AdminCustomOverlay): string | null {
  return overlay.last_error_code === "collection_deleted"
    ? t("web.admin.settings.appearance.customOverlays.statusError.collectionDeleted")
    : null;
}

export function CustomOverlaysManager() {
  const t = useT();
  const { data: overlays = [], isLoading, isError, refetch } = useAdminCustomOverlays();

  const updateOverlay = useUpdateCustomOverlay();
  const deleteOverlay = useDeleteCustomOverlay();
  const [confirmDelete, setConfirmDelete] = useState<AdminCustomOverlay | null>(null);
  // An edit or delete sent while another edit is in flight would carry an
  // ETag that edit supersedes and fail with 412, so the list waits for it.
  // The shared mutation tracks only its latest call, which is why this
  // covers every row rather than the one being edited.
  const editPending = updateOverlay.isPending;

  return (
    <div className="space-y-4">
      <p className="text-muted-foreground max-w-2xl text-[0.8125rem] leading-relaxed">
        {t("web.admin.settings.appearance.customOverlays.description", {
          code: (chunks) => <code className="text-foreground font-mono text-xs">{chunks}</code>,
        })}
      </p>

      {isLoading ? (
        <p className="text-muted-foreground text-sm">
          {t("web.admin.settings.appearance.customOverlays.loading")}
        </p>
      ) : isError ? (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-dashed px-4 py-4 text-sm">
          <p className="text-destructive flex items-center gap-2">
            <AlertCircle className="h-4 w-4 shrink-0" aria-hidden="true" />
            <span>{t("web.common.ui.loadError.generic")}</span>
          </p>
          <Button type="button" variant="outline" size="sm" onClick={() => void refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      ) : overlays.length === 0 ? (
        <p className="text-muted-foreground rounded-lg border border-dashed px-4 py-5 text-sm">
          {t("web.admin.settings.appearance.customOverlays.empty")}
        </p>
      ) : (
        <div className="divide-border/50 divide-y rounded-xl border">
          {overlays.map((ov) => {
            const statusError = overlayStatusError(t, ov);
            return (
              <div
                key={ov.slug}
                className="flex flex-col gap-3 px-4 py-3 sm:flex-row sm:items-center sm:justify-between"
              >
                <div className="min-w-0 flex-1 space-y-1">
                  <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                    <span dir="auto" className="text-sm font-medium break-words">
                      {ov.name}
                    </span>
                    <span className="bg-muted text-muted-foreground shrink-0 rounded-full px-2 py-0.5 text-[0.6875rem] font-medium whitespace-nowrap">
                      {sourceSummary(t, ov)}
                    </span>
                    <span className="text-muted-foreground shrink-0 text-xs whitespace-nowrap tabular-nums">
                      {t("web.admin.settings.appearance.customOverlays.titleCount", {
                        count: ov.item_count,
                      })}
                    </span>
                  </div>
                  {ov.description ? (
                    <p dir="auto" className="text-muted-foreground text-xs break-words">
                      {ov.description}
                    </p>
                  ) : null}
                  {statusError ? (
                    <p className="text-destructive flex items-start gap-1.5 text-xs">
                      <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                      <span className="min-w-0 break-words">{statusError}</span>
                    </p>
                  ) : null}
                </div>

                <div className="flex flex-wrap items-center gap-2 sm:shrink-0">
                  <Select
                    value={ov.default_position}
                    disabled={editPending}
                    onValueChange={(pos) =>
                      updateOverlay.mutate({
                        slug: ov.slug,
                        etag: ov.etag,
                        patch: { default_position: pos as OverlayPosition },
                      })
                    }
                  >
                    <SelectTrigger
                      className="min-w-36"
                      aria-label={t("web.admin.settings.appearance.overlays.position", {
                        label: ov.name,
                      })}
                    >
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {POSITION_OPTIONS.map((opt) => (
                        <SelectItem key={opt.value} value={opt.value}>
                          {opt.label}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>

                  <Switch
                    checked={ov.default_enabled}
                    disabled={editPending}
                    aria-label={t("web.admin.settings.appearance.overlays.show", {
                      label: ov.name,
                    })}
                    onCheckedChange={(checked) =>
                      updateOverlay.mutate({
                        slug: ov.slug,
                        etag: ov.etag,
                        patch: { default_enabled: checked },
                      })
                    }
                  />

                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    aria-label={t("web.admin.settings.appearance.customOverlays.deleteLabel", {
                      name: ov.name,
                    })}
                    disabled={editPending}
                    onClick={() => setConfirmDelete(ov)}
                  >
                    <Trash2 className="h-4 w-4" aria-hidden="true" />
                  </Button>
                </div>
              </div>
            );
          })}
        </div>
      )}

      <ConfirmDialog
        open={confirmDelete !== null}
        onOpenChange={(open) => {
          if (!open) setConfirmDelete(null);
        }}
        title={
          confirmDelete
            ? t("web.admin.settings.appearance.customOverlays.deleteConfirm.title", {
                name: confirmDelete.name,
              })
            : ""
        }
        description={t("web.admin.settings.appearance.customOverlays.deleteConfirm.description")}
        confirmLabel={t("web.admin.settings.appearance.customOverlays.deleteConfirm.confirm")}
        variant="destructive"
        isPending={deleteOverlay.isPending}
        onConfirm={() => {
          if (!confirmDelete) return;
          deleteOverlay.mutate(confirmDelete.slug, {
            etag: confirmDelete.etag,
            onSuccess: () => setConfirmDelete(null),
            onError: () => setConfirmDelete(null),
          });
        }}
      />
    </div>
  );
}
