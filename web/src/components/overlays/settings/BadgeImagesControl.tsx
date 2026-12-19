import { useId, useState } from "react";
import { Plus, X } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import type { OverlayDef, OverlayImage, OverlayItemConfig } from "@/lib/overlays";

const NONE = "__none__";

function ImageSelect({
  value,
  images,
  label,
  noneLabel,
  onChange,
}: {
  value: string | undefined;
  images: readonly OverlayImage[];
  label: string;
  noneLabel: string;
  onChange: (next: string | undefined) => void;
}) {
  const t = useT();
  return (
    <Select
      value={value ?? NONE}
      onValueChange={(next) => onChange(next === NONE ? undefined : next)}
    >
      <SelectTrigger className="w-full min-w-0" aria-label={label}>
        <SelectValue />
      </SelectTrigger>
      {/* A long image name is cut, not grown past the screen: the trigger, the menu
          and each level down to the name can shrink. */}
      <SelectContent className="max-w-[calc(100vw-2rem)]">
        <SelectItem value={NONE}>{noneLabel}</SelectItem>
        {images.map((image) => (
          <SelectItem key={image.ref} value={image.ref} className="*:last:min-w-0">
            <span className="flex min-w-0 items-center gap-2">
              <img src={image.url} alt="" className="h-4 w-auto max-w-12 object-contain" />
              <span dir="auto" className="truncate">
                {image.name}
              </span>
            </span>
          </SelectItem>
        ))}
        {/* A ref the library no longer holds still shows, so it can be cleared. */}
        {value && !images.some((image) => image.ref === value) ? (
          <SelectItem value={value}>{t("web.settings.overlays.images.removed")}</SelectItem>
        ) : null}
      </SelectContent>
    </Select>
  );
}

/**
 * Uploaded images on one badge: one in the icon's place, and per-value images
 * that replace the whole badge while its value matches ("2160p" → a 4K logo).
 */
export function BadgeImagesControl({
  def,
  config,
  images,
  onChange,
}: {
  def: Pick<OverlayDef, "label" | "getValueKey" | "valueKeySuggestions">;
  config: OverlayItemConfig;
  images: readonly OverlayImage[];
  onChange: (next: Partial<OverlayItemConfig>) => void;
}) {
  const t = useT();
  const [newKey, setNewKey] = useState("");
  const [newImage, setNewImage] = useState<string | undefined>(undefined);
  const suggestionsId = useId();
  const valueImages = config.valueImages ?? {};
  const entries = Object.entries(valueImages);
  const setValueImages = (next: Record<string, string>) =>
    onChange({ valueImages: Object.keys(next).length > 0 ? next : undefined });
  const trimmedKey = newKey.trim();
  const canAdd = trimmedKey.length > 0 && trimmedKey.length <= 64 && newImage !== undefined;

  return (
    <div className="space-y-3">
      <div className="space-y-1.5">
        <p className="text-sm font-medium">{t("web.settings.overlays.images.iconImage")}</p>
        <ImageSelect
          value={config.image}
          images={images}
          label={t("web.settings.overlays.images.iconImageLabel", { badge: def.label })}
          noneLabel={t("web.settings.overlays.images.builtInIcon")}
          onChange={(image) => onChange({ image })}
        />
      </div>
      {def.getValueKey ? (
        <div className="space-y-1.5">
          <p className="text-sm font-medium">{t("web.settings.overlays.images.valueImages")}</p>
          <p className="text-muted-foreground text-[0.8125rem] leading-relaxed">
            {t("web.settings.overlays.images.valueImagesHelp")}
          </p>
          {entries.map(([key, ref]) => (
            <div key={key} className="flex items-center gap-2">
              <span className="w-20 shrink-0 truncate text-sm" title={key}>
                {key}
              </span>
              <ImageSelect
                value={ref}
                images={images}
                label={t("web.settings.overlays.images.imageFor", { value: key })}
                noneLabel={t("web.settings.overlays.images.noImage")}
                onChange={(next) => {
                  const rest = { ...valueImages };
                  if (next) rest[key] = next;
                  else delete rest[key];
                  setValueImages(rest);
                }}
              />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t("web.settings.overlays.images.removeFor", { value: key })}
                onClick={() => {
                  const rest = { ...valueImages };
                  delete rest[key];
                  setValueImages(rest);
                }}
              >
                <X className="h-4 w-4" aria-hidden="true" />
              </Button>
            </div>
          ))}
          {entries.length < 32 ? (
            <div className="flex items-center gap-2">
              <Input
                value={newKey}
                onChange={(event) => setNewKey(event.target.value)}
                placeholder={t("web.settings.overlays.images.value")}
                aria-label={t("web.settings.overlays.images.value")}
                list={def.valueKeySuggestions ? suggestionsId : undefined}
                className="w-24 shrink-0"
                maxLength={64}
              />
              {def.valueKeySuggestions ? (
                <datalist id={suggestionsId}>
                  {def.valueKeySuggestions
                    .filter((suggestion) => !(suggestion in valueImages))
                    .map((suggestion) => (
                      <option key={suggestion} value={suggestion} />
                    ))}
                </datalist>
              ) : null}
              <ImageSelect
                value={newImage}
                images={images}
                label={t("web.settings.overlays.images.newValueImage")}
                noneLabel={t("web.settings.overlays.images.pickImage")}
                onChange={setNewImage}
              />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t("web.settings.overlays.images.addValueImage")}
                disabled={!canAdd}
                onClick={() => {
                  if (!canAdd || newImage === undefined) return;
                  setValueImages({ ...valueImages, [trimmedKey]: newImage });
                  setNewKey("");
                  setNewImage(undefined);
                }}
              >
                <Plus className="h-4 w-4" aria-hidden="true" />
              </Button>
            </div>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}
