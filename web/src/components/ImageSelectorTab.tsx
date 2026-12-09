import { useState, useMemo, useCallback, useEffect, useRef, type ChangeEvent } from "react";
import { joinList } from "@/lib/appLocale";
import { Check, Loader2, AlertCircle, Upload } from "lucide-react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { ScrollArea } from "@/components/ui/scroll-area";
import type { ItemDetail, RemoteImage } from "@/api/types";
import {
  useItemImages,
  useApplyItemImage,
  useItemImageWritePending,
  useItemMetadataResetPending,
  useItemMetadataSavePending,
  useUploadItemImage,
} from "@/hooks/queries/items";
import { numberText, useT, type MessageKey } from "@/i18n";

import { cn } from "@/lib/utils";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { FloatingSaveBar } from "@/components/FloatingSaveBar";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";

export type ImageTab = "poster" | "backdrop" | "logo" | "still";

const IMAGE_TABS: {
  key: ImageTab;
  label: MessageKey;
  upload: MessageKey;
  apply: MessageKey;
  aspect: string;
}[] = [
  {
    key: "poster",
    label: "web.item.images.posters",
    upload: "web.item.images.uploadPoster",
    apply: "web.item.images.applyPoster",
    aspect: "aspect-[2/3]",
  },
  {
    key: "backdrop",
    label: "web.item.images.backdrops",
    upload: "web.item.images.uploadBackdrop",
    apply: "web.item.images.applyBackdrop",
    aspect: "aspect-video",
  },
  {
    key: "logo",
    label: "web.item.images.logos",
    upload: "web.item.images.uploadLogo",
    apply: "web.item.images.applyLogo",
    aspect: "aspect-video",
  },
  {
    key: "still",
    label: "web.item.images.stills",
    upload: "web.item.images.uploadStill",
    apply: "web.item.images.applyStill",
    aspect: "aspect-video",
  },
];

// Seasons store a poster and a backdrop; the server rejects logos for them.
const SEASON_TABS = IMAGE_TABS.filter((tab) => tab.key === "poster" || tab.key === "backdrop");
// Movies and series store a poster, a backdrop and a logo.
const ITEM_TABS = IMAGE_TABS.filter((tab) => tab.key !== "still");
// Episodes store only a still.
const EPISODE_TABS = IMAGE_TABS.filter((tab) => tab.key === "still");

// The server takes JPEG, PNG and WebP uploads up to 10 MiB.
const UPLOAD_TYPES = ["image/jpeg", "image/png", "image/webp"];
const MAX_UPLOAD_BYTES = 10 * 1024 * 1024;

// An uploaded image is listed only while the item shows it, so it is always
// the current one.
function isUploadedImage(img: RemoteImage) {
  return img.original_url.startsWith("upload://");
}

interface ImageSelectorTabProps {
  item: ItemDetail;
  enabled: boolean;
  /**
   * In the page (Metadata Manager) the grid can run long, so a chosen image is
   * applied or dropped from the floating save bar instead of a button below it.
   */
  inline?: boolean;
  /**
   * When the host switches image slots (Artwork master-detail rail), hide the
   * internal Posters/Backdrops/Logos tabs and keep providers + actions on one row.
   */
  controlledTab?: ImageTab;
  /**
   * Reports whether the user has an unapplied image selected so a host rail
   * can confirm before switching slots or unmounting this picker.
   */
  onDirtyChange?: (dirty: boolean) => void;
}

export default function ImageSelectorTab({
  item,
  enabled,
  inline = false,
  controlledTab,
  onDirtyChange,
}: ImageSelectorTabProps) {
  const t = useT();
  const availableTabs =
    item.type === "season" ? SEASON_TABS : item.type === "episode" ? EPISODE_TABS : ITEM_TABS;
  const [ownTab, setOwnTab] = useState<ImageTab>(controlledTab ?? availableTabs[0]!.key);
  const activeTab = controlledTab ?? ownTab;
  const [textlessOnly, setTextlessOnly] = useState(false);
  // null shows every provider's choices.
  const [providerFilter, setProviderFilter] = useState<string | null>(null);
  const [selectedImage, setSelectedImage] = useState<RemoteImage | null>(null);
  const [pendingOwnTab, setPendingOwnTab] = useState<ImageTab | null>(null);
  // Reset local selection and filters after the host confirms a slot change.
  const [seenControlledTab, setSeenControlledTab] = useState(controlledTab);
  if (controlledTab !== seenControlledTab) {
    setSeenControlledTab(controlledTab);
    setSelectedImage(null);
    setTextlessOnly(false);
    setProviderFilter(null);
  }
  // Track which images were applied in this session (original_url per type).
  const [appliedImages, setAppliedImages] = useState<Record<string, string>>({});

  const { data, isLoading, isError, isFetching, refetch } = useItemImages(item.content_id, enabled);
  const applyMutation = useApplyItemImage();
  const uploadMutation = useUploadItemImage();
  const fileInputRef = useRef<HTMLInputElement>(null);
  // Another mounted or recently unmounted picker for this item may still have
  // an image write running, and a metadata save or reset writes the lock list.
  const imageWriting = useItemImageWritePending(item.content_id);
  const metadataSaving = useItemMetadataSavePending(item.content_id);
  const resetting = useItemMetadataResetPending(item.content_id);
  const pending =
    applyMutation.isPending ||
    uploadMutation.isPending ||
    imageWriting ||
    metadataSaving ||
    resetting;

  const images = useMemo(() => data?.images ?? [], [data]);

  const current = data?.current;
  const providerErrors = data?.provider_errors;

  const tabConfig = IMAGE_TABS.find((tab) => tab.key === activeTab)!;

  const { providers, visibleImages, filteredImages, activeProvider } = useMemo(() => {
    const ofType = images.filter((img) => img.type === activeTab);
    const visible =
      textlessOnly && activeTab !== "logo" && activeTab !== "still"
        ? ofType.filter((img) => img.language === "")
        : ofType;
    // Chips follow the server's order, so local artwork's chip comes first.
    const counts = new Map<string, number>(ofType.map((img) => [img.provider_id, 0]));
    for (const img of visible) counts.set(img.provider_id, (counts.get(img.provider_id) ?? 0) + 1);
    // A filter for a provider that is no longer listed falls back to All.
    const active = providerFilter !== null && counts.has(providerFilter) ? providerFilter : null;
    return {
      providers: [...counts].map(([id, count]) => ({ id, count })),
      visibleImages: visible,
      filteredImages:
        active === null ? visible : visible.filter((img) => img.provider_id === active),
      activeProvider: active,
    };
  }, [images, activeTab, textlessOnly, providerFilter]);

  const selectProvider = (id: string | null) => {
    setProviderFilter(id);
    setSelectedImage(null);
  };

  // The "current" image for this tab. We first check session-local applied
  // images (which use original_url), then fall back to the server's stored
  // path (which may be an S3 key or a plugin path depending on cache state).
  const currentOriginalUrl = appliedImages[activeTab] ?? "";
  const currentStoredPath = useMemo(() => {
    if (!current) return "";
    switch (activeTab) {
      case "poster":
        return current.poster_url ?? "";
      case "backdrop":
        return current.backdrop_url ?? "";
      case "logo":
        return current.logo_url ?? "";
      case "still":
        return current.still_url ?? "";
    }
  }, [current, activeTab]);

  const handleApply = useCallback(() => {
    if (!selectedImage || pending) return;
    const submitted = selectedImage;
    applyMutation.mutate(
      {
        item,
        request: {
          original_url: submitted.original_url,
          type: submitted.type,
          provider_id: submitted.provider_id,
        },
      },
      {
        onSuccess: () => {
          setAppliedImages((prev) => ({
            ...prev,
            [submitted.type]: submitted.original_url,
          }));
          // Only clear the draft if it still belongs to the write that finished.
          setSelectedImage((current) =>
            current &&
            current.type === submitted.type &&
            current.original_url === submitted.original_url &&
            current.provider_id === submitted.provider_id
              ? null
              : current,
          );
        },
      },
    );
  }, [selectedImage, pending, applyMutation, item]);
  // A chosen image that was never applied counts as an unsaved change.
  const hasSelection = selectedImage !== null;
  useReportUnsavedChanges(inline && hasSelection);
  useEffect(() => {
    onDirtyChange?.(hasSelection);
  }, [onDirtyChange, hasSelection]);
  useEffect(() => () => onDirtyChange?.(false), [onDirtyChange]);

  const switchOwnTab = (next: ImageTab) => {
    setOwnTab(next);
    setSelectedImage(null);
    setTextlessOnly(false);
    setProviderFilter(null);
  };

  const handleUpload = (event: ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0];
    // Clear the input so choosing the same file again uploads it again.
    event.target.value = "";
    // The picker may have opened before a save, reset or other image write
    // started; don't start this one beside it.
    if (!file || pending) return;
    // A browser that cannot name the type leaves it empty; the server checks
    // those bytes itself.
    if (file.type && !UPLOAD_TYPES.includes(file.type)) {
      toast.error(t("web.item.images.wrongType"));
      return;
    }
    if (file.size > MAX_UPLOAD_BYTES) {
      toast.error(t("web.item.images.tooLarge"));
      return;
    }
    const type = activeTab;
    const draftAtUpload = selectedImage;
    uploadMutation.mutate(
      { item, type, file },
      {
        onSuccess: () => {
          // The list marks the upload as current once it reloads.
          setAppliedImages((prev) => {
            const next = { ...prev };
            delete next[type];
            return next;
          });
          // Only clear a draft that predates this upload on the same slot.
          setSelectedImage((current) =>
            current && current.type === type && current === draftAtUpload ? null : current,
          );
        },
      },
    );
  };

  const providerFilterChips = providers.length > 1 && (
    <div
      role="group"
      aria-label={t("web.item.images.filterByProvider")}
      className="flex shrink-0 flex-wrap items-center gap-1"
    >
      {[{ id: null, count: visibleImages.length }, ...providers].map((p) => (
        <button
          key={p.id === null ? "all" : `provider:${p.id}`}
          type="button"
          aria-pressed={activeProvider === p.id}
          onClick={() => selectProvider(p.id)}
          className={cn(
            "flex items-center gap-1 rounded-md px-2.5 py-1 text-[0.6875rem] font-medium transition-colors",
            activeProvider === p.id
              ? "bg-primary/10 text-primary"
              : "text-muted-foreground hover:bg-muted hover:text-foreground",
          )}
        >
          {p.id === null ? t("web.item.images.allProviders") : p.id.toUpperCase()}
          <span className="text-muted-foreground font-normal tabular-nums">
            {numberText(p.count)}
          </span>
        </button>
      ))}
    </div>
  );

  return (
    <div className="flex h-full min-h-0 flex-col gap-3">
      {/* Info banner; in the page the save bar applies a choice instead. */}
      {!inline && (
        <div className="bg-muted/50 text-muted-foreground shrink-0 rounded-lg px-3 py-2 text-[0.6875rem]">
          {t("web.item.images.immediateNotice")}
        </div>
      )}

      {item.type === "season" && (
        <div className="flex shrink-0 items-center gap-2 rounded-lg border border-amber-500/20 bg-amber-500/5 px-3 py-1.5 text-[0.6875rem] text-amber-800 dark:text-amber-300">
          <AlertCircle className="size-3.5 shrink-0" />
          <span>{t("web.item.images.seasonNotice")}</span>
        </div>
      )}

      {/* Toolbar: slot tabs (standalone) or provider chips (when host picks the slot), plus Textless & Upload */}
      <div className="flex shrink-0 flex-wrap items-center gap-1.5">
        {controlledTab === undefined
          ? availableTabs.map((tab) => (
              <button
                key={tab.key}
                type="button"
                onClick={() => {
                  if (tab.key === activeTab) return;
                  if (selectedImage !== null) {
                    setPendingOwnTab(tab.key);
                    return;
                  }
                  switchOwnTab(tab.key);
                }}
                className={cn(
                  "rounded-md px-3 py-1.5 text-[0.75rem] font-medium transition-colors",
                  activeTab === tab.key
                    ? "bg-primary text-primary-foreground"
                    : "text-muted-foreground hover:bg-muted hover:text-foreground",
                )}
              >
                {t(tab.label)}
              </button>
            ))
          : providerFilterChips}

        <div className="ms-auto flex items-center gap-1">
          {/* Textless filter, hidden for logos and stills, which carry no language */}
          {activeTab !== "logo" && activeTab !== "still" && (
            <button
              type="button"
              onClick={() => {
                setTextlessOnly(!textlessOnly);
                // Don't leave a selection the filter hides ready to apply.
                setSelectedImage(null);
              }}
              className={cn(
                "rounded-md px-2.5 py-1.5 text-[0.6875rem] font-medium transition-colors",
                textlessOnly
                  ? "bg-primary/10 text-primary"
                  : "text-muted-foreground hover:text-foreground",
              )}
            >
              {t("web.item.images.textless")}
            </button>
          )}

          {/* Upload your own image; it is listed with the local choices. */}
          <button
            type="button"
            onClick={() => fileInputRef.current?.click()}
            disabled={pending}
            aria-label={t(tabConfig.upload)}
            className="text-muted-foreground hover:bg-muted hover:text-foreground flex items-center gap-1 rounded-md px-2.5 py-1.5 text-[0.6875rem] font-medium transition-colors disabled:pointer-events-none disabled:opacity-50"
          >
            {uploadMutation.isPending ? (
              <Loader2 className="size-3.5 animate-spin" />
            ) : (
              <Upload className="size-3.5" />
            )}
            {uploadMutation.isPending
              ? t("web.item.images.uploading")
              : t("web.item.images.upload")}
          </button>
          <input
            ref={fileInputRef}
            type="file"
            accept={UPLOAD_TYPES.join(",")}
            className="hidden"
            tabIndex={-1}
            aria-hidden="true"
            data-testid="image-upload-input"
            onChange={handleUpload}
          />
          {/* Apply sits with the other image actions, not below the grid, so
              the grid keeps the dialog's height. The page uses the save bar. */}
          {!inline && selectedImage && (
            <Button onClick={handleApply} disabled={pending} size="sm" className="ms-1 h-7 text-xs">
              {applyMutation.isPending ? (
                <>
                  <Loader2 className="size-3.5 animate-spin" />
                  {t("web.item.dialog.applying")}
                </>
              ) : (
                t(tabConfig.apply)
              )}
            </Button>
          )}
        </div>
      </div>

      {/* Provider filter on its own row only when standalone slot tabs take the first row */}
      {controlledTab === undefined && providerFilterChips}

      {/* Provider errors */}
      {providerErrors && Object.keys(providerErrors).length > 0 && (
        <div className="flex shrink-0 items-center gap-2 rounded-lg border border-amber-500/20 bg-amber-500/5 px-3 py-1.5 text-[0.6875rem] text-amber-800 dark:text-amber-300">
          <AlertCircle className="size-3.5 shrink-0" />
          <span>
            {t("web.item.images.providerErrors", {
              providers: joinList(Object.keys(providerErrors).map((k) => k.toUpperCase())),
            })}
          </span>
        </div>
      )}

      {/* Refresh error when cached images remain visible */}
      {isError && data && (
        <div
          role="alert"
          className="border-destructive/30 bg-destructive/10 text-destructive-label flex shrink-0 items-center justify-between gap-2 rounded-lg border px-3 py-1.5 text-xs"
        >
          <span>{t("web.item.images.loadFailed")}</span>
          <Button
            size="sm"
            variant="outline"
            disabled={isFetching}
            onClick={() => void refetch()}
            className="h-6 px-2 text-xs"
          >
            {t("common.tryAgain")}
          </Button>
        </div>
      )}

      {/* Image grid */}
      {isLoading && !data ? (
        <div className="flex flex-1 items-center justify-center">
          <Loader2 className="text-muted-foreground size-6 animate-spin" />
        </div>
      ) : isError && !data ? (
        <div
          role="alert"
          className="flex flex-1 flex-col items-center justify-center gap-3 p-6 text-center"
        >
          <p className="text-muted-foreground text-sm">{t("web.item.images.loadFailed")}</p>
          <Button size="sm" variant="outline" disabled={isFetching} onClick={() => void refetch()}>
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : filteredImages.length === 0 ? (
        <div className="flex flex-1 items-center justify-center">
          <p className="text-muted-foreground text-sm">
            {textlessOnly ? t("web.item.images.noTextless") : t("web.item.images.noImages")}
          </p>
        </div>
      ) : (
        <ScrollArea className="min-h-0 flex-1">
          <div
            className={cn(
              "grid p-0.5 pe-3 pb-1",
              controlledTab !== undefined ? "gap-3" : "gap-2.5",
              activeTab === "poster"
                ? "grid-cols-[repeat(auto-fill,minmax(145px,1fr))] sm:grid-cols-[repeat(auto-fill,minmax(168px,1fr))]"
                : "grid-cols-1 sm:grid-cols-[repeat(auto-fill,minmax(260px,1fr))]",
            )}
          >
            {filteredImages.map((img, index) => {
              const isSelected = selectedImage === img;
              const isCurrent =
                isUploadedImage(img) ||
                img.original_url === currentOriginalUrl ||
                img.original_url === currentStoredPath;
              const isLogo = activeTab === "logo";

              return (
                <button
                  key={`${img.provider_id}-${img.original_url}-${index}`}
                  type="button"
                  onClick={() => setSelectedImage(isSelected ? null : img)}
                  className={cn(
                    "group relative overflow-hidden rounded-lg border transition-all",
                    isSelected
                      ? "border-primary ring-primary/30 ring-2"
                      : isCurrent
                        ? "border-primary/50"
                        : "border-border hover:border-foreground/20",
                  )}
                >
                  <div
                    className={cn(
                      tabConfig.aspect,
                      "bg-muted",
                      isLogo &&
                        "bg-[repeating-conic-gradient(var(--muted)_0_25%,transparent_0_50%)] bg-[length:16px_16px]",
                    )}
                  >
                    <img
                      src={img.url}
                      alt=""
                      loading="lazy"
                      decoding="async"
                      className={cn(
                        "absolute inset-0 h-full w-full",
                        isLogo ? "object-contain p-3" : "object-cover",
                      )}
                      onError={(e) => {
                        e.currentTarget.style.display = "none";
                      }}
                    />
                  </div>

                  {/* Current indicator */}
                  {isCurrent && (
                    <div className="bg-primary text-primary-foreground absolute start-1 top-1 flex items-center gap-0.5 rounded px-1.5 py-0.5 text-[0.5625rem] font-semibold">
                      <Check className="size-2.5" />
                      {t("web.item.images.current")}
                    </div>
                  )}

                  {/* Selected indicator */}
                  {isSelected && !isCurrent && (
                    <div className="bg-primary text-primary-foreground absolute end-1 top-1 flex size-5 items-center justify-center rounded-full">
                      <Check className="size-3" />
                    </div>
                  )}

                  {/* Provider badge */}
                  <div className="absolute end-1 bottom-1">
                    <Badge
                      variant="secondary"
                      className="bg-black/60 px-1 py-0 text-[0.5625rem] text-white backdrop-blur-sm"
                    >
                      {img.provider_id.toUpperCase()}
                    </Badge>
                  </div>
                </button>
              );
            })}
          </div>
        </ScrollArea>
      )}

      {inline && selectedImage && (
        <FloatingSaveBar
          title={item.title}
          saving={applyMutation.isPending && applyMutation.variables?.request.type === activeTab}
          disabled={pending}
          onDiscard={() => setSelectedImage(null)}
          onSave={handleApply}
          saveLabel={t(tabConfig.apply)}
          savingLabel={t("web.item.dialog.applying")}
        />
      )}

      <ConfirmDialog
        open={pendingOwnTab !== null}
        onOpenChange={(open) => {
          if (!open) setPendingOwnTab(null);
        }}
        title={t("web.shell.unsavedChanges.title")}
        description={t("web.shell.unsavedChanges.description")}
        confirmLabel={t("web.shell.unsavedChanges.discard")}
        variant="destructive"
        onConfirm={() => {
          if (!pendingOwnTab) return;
          const next = pendingOwnTab;
          setPendingOwnTab(null);
          switchOwnTab(next);
        }}
      />
    </div>
  );
}
