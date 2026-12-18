import { useState } from "react";
import { AlertCircle, RefreshCw, Trash2 } from "lucide-react";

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
  useAdminOverlayCapabilities,
  useDeleteCustomOverlay,
  useRefreshCustomOverlay,
  useUpdateCustomOverlay,
  type AdminCustomOverlay,
} from "@/hooks/queries/admin/customOverlays";
import { appIntl, useT, type MessageKey, type Translate } from "@/i18n";
import { POSITION_OPTIONS, type OverlayPosition } from "@/lib/overlays";

const FIELD_LABEL_KEYS: Readonly<Record<string, MessageKey>> = {
  genre: "web.collections.builder.fieldGenre",
  studio: "web.collections.builder.fieldStudio",
  network: "web.collections.builder.fieldNetwork",
  original_language: "web.collections.builder.fieldOriginalLanguage",
  content_rating: "web.collections.builder.fieldContentRating",
  advisory_age: "web.settings.overlays.badge.advisoryAge.label",
  show_status: "web.settings.overlays.badge.showStatus.label",
  year: "web.collections.builder.fieldYear",
  runtime: "web.settings.overlays.badge.runtime.label",
  release_date: "web.collections.builder.fieldReleaseDate",
  type: "web.collections.builder.fieldType",
  rating_imdb: "web.collections.builder.fieldRatingImdb",
  rating_tmdb: "web.collections.builder.fieldRatingTmdb",
  rating_rt_critic: "web.collections.builder.fieldRatingRtCritic",
  rating_rt_audience: "web.collections.builder.fieldRatingRtAudience",
  resolution: "web.collections.builder.fieldResolution",
  hdr: "web.collections.builder.fieldHdr",
  audio: "web.settings.overlays.badge.audio.label",
  audio_channels: "web.player.info.audioChannels",
  video_codec: "web.player.info.videoCodec",
  container: "web.settings.overlays.badge.container.label",
  aspect_ratio: "web.settings.overlays.badge.aspectRatio.label",
  release_type: "web.settings.overlays.badge.releaseType.label",
  edition: "web.settings.overlays.badge.edition.label",
};

function sourceSummary(t: Translate, overlay: AdminCustomOverlay): string {
  if (overlay.source === "items") {
    return overlay.managed_by
      ? t("web.admin.settings.appearance.customOverlays.source.apiManaged", {
          tool: overlay.managed_by,
        })
      : t("web.admin.settings.appearance.customOverlays.source.apiItems");
  }
  if (overlay.source === "collection") {
    return t("web.admin.settings.appearance.customOverlays.source.collection");
  }
  if (overlay.source === "rule") {
    return t("web.admin.settings.appearance.customOverlays.source.rule");
  }
  if (overlay.label_mode === "field" && overlay.value_field) {
    const key = FIELD_LABEL_KEYS[overlay.value_field];
    return t("web.admin.settings.appearance.customOverlays.source.field", {
      field: key ? t(key) : overlay.value_field,
    });
  }
  return t("web.admin.settings.appearance.customOverlays.source.all");
}

function overlayStatusError(
  t: Translate,
  overlay: AdminCustomOverlay,
  maxRuleMatches: number,
  maxRankedRuleMatches: number,
): string | null {
  switch (overlay.last_error_code) {
    case "collection_deleted":
      return t("web.admin.settings.appearance.customOverlays.statusError.collectionDeleted");
    case "match_cap_exceeded": {
      const cap = overlay.label_mode === "rank" ? maxRankedRuleMatches : maxRuleMatches;
      return t("web.admin.settings.appearance.customOverlays.statusError.matchCapExceeded", {
        max: appIntl().formatNumber(cap),
      });
    }
    case "invalid_rule":
      return t("web.admin.settings.appearance.customOverlays.statusError.invalidRule");
    case "refresh_failed":
      return t("web.admin.settings.appearance.customOverlays.statusError.refreshFailed");
    default:
      return overlay.last_error || null;
  }
}

export function CustomOverlaysManager() {
  const t = useT();
  const { data: overlays = [], isLoading, isError, refetch } = useAdminCustomOverlays();
  const { data: capabilities } = useAdminOverlayCapabilities();

  const updateOverlay = useUpdateCustomOverlay();
  const deleteOverlay = useDeleteCustomOverlay();
  const refreshOverlay = useRefreshCustomOverlay();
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
            const statusError = overlayStatusError(
              t,
              ov,
              capabilities?.max_rule_matches ?? 50_000,
              capabilities?.max_ranked_rule_matches ?? 10_000,
            );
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
                    {ov.source !== "all" ? (
                      <span className="text-muted-foreground shrink-0 text-xs whitespace-nowrap tabular-nums">
                        {t("web.admin.settings.appearance.customOverlays.titleCount", {
                          count: ov.item_count,
                        })}
                      </span>
                    ) : null}
                    {ov.refresh_pending ? (
                      <span className="text-muted-foreground shrink-0 text-xs whitespace-nowrap">
                        {t("web.admin.settings.appearance.customOverlays.refreshing")}
                      </span>
                    ) : null}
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

                  {ov.source === "rule" ? (
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      title={t("web.admin.settings.appearance.customOverlays.refreshTitle")}
                      aria-label={t("web.admin.settings.appearance.customOverlays.refreshLabel", {
                        name: ov.name,
                      })}
                      disabled={refreshOverlay.isPending}
                      onClick={() => refreshOverlay.mutate(ov.slug)}
                    >
                      <RefreshCw className="h-4 w-4" aria-hidden="true" />
                    </Button>
                  ) : null}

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
