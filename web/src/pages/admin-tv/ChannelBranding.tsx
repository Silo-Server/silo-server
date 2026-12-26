import { useEffect, useId, useRef } from "react";
import { Ban, Check, ImageUp, Trash2 } from "lucide-react";

import { TV_LOGO_ACCEPT } from "@/api/v2/adminTv";
import type { TVChannelColor } from "@/api/v2/tv";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { CHANNEL_COLORS } from "@/lib/tv/channelColor";
import { cn } from "@/lib/utils";

import { KEEP_LOGO, logoPreviewUrl, logoTooLarge, type LogoDraft } from "./logoDraft";
import { TvFieldError } from "./tvPresentation";
import { COLOR_LABEL } from "./tvText";

/**
 * The channel's color: one of the names the server takes, or none. A set of
 * radio buttons drawn as swatches, each named for a screen reader; the values
 * behind the names are the theme's (app.css, "TV channel colors").
 */
export function ChannelColorPicker({
  value,
  onChange,
  error,
  errorId,
}: {
  value: TVChannelColor | "";
  onChange: (color: TVChannelColor | "") => void;
  /** The server's refusal of the color, when a save was refused for it. */
  error?: string;
  errorId: string;
}) {
  const t = useT();
  const name = useId();
  const helpId = useId();
  const options: (TVChannelColor | "")[] = ["", ...CHANNEL_COLORS];
  return (
    <fieldset
      className="min-w-0 space-y-2"
      aria-describedby={error ? `${helpId} ${errorId}` : helpId}
    >
      <legend className="text-sm leading-none font-medium">
        {t("web.admin.tv.channels.field.color")}
      </legend>
      <div className="flex flex-wrap gap-2">
        {options.map((color) => {
          const label = color ? t(COLOR_LABEL[color]) : t("web.admin.tv.channels.color.none");
          const checked = value === color;
          return (
            <label key={color || "none"} title={label} className="relative cursor-pointer">
              <input
                type="radio"
                name={name}
                value={color}
                checked={checked}
                onChange={() => onChange(color)}
                className="peer sr-only"
              />
              <span
                aria-hidden="true"
                data-channel-color={color || undefined}
                className={cn(
                  "tv-channel-tile flex size-9 items-center justify-center rounded-lg max-lg:size-11",
                  "peer-checked:ring-foreground peer-checked:ring-offset-background peer-checked:ring-2 peer-checked:ring-offset-2",
                  "peer-focus-visible:outline-ring peer-focus-visible:outline-2 peer-focus-visible:outline-offset-4",
                  "peer-disabled:cursor-not-allowed peer-disabled:opacity-50",
                )}
              >
                {color ? (
                  checked ? (
                    <Check className="size-4" />
                  ) : null
                ) : (
                  <Ban className="text-muted-foreground size-4" />
                )}
              </span>
              <span className="sr-only">{label}</span>
            </label>
          );
        })}
      </div>
      <p id={helpId} className="text-muted-foreground text-xs wrap-anywhere">
        {t("web.admin.tv.channels.field.colorHelp")}
      </p>
      <TvFieldError id={errorId}>{error}</TvFieldError>
    </fieldset>
  );
}

/**
 * The channel's logo, staged like every other field: a new image is shown on
 * the channel's color at once and uploaded when the page is saved; Remove
 * leaves the channel's initials on its color. Nothing is sent from here.
 */
export function ChannelLogoField({
  name,
  color,
  storedUrl,
  draft,
  onChange,
  disabled = false,
  error,
  chooseId,
  sourceUrl,
}: {
  /** The channel's name, for the initials shown without a logo. */
  name: string;
  color: TVChannelColor | "";
  /** The logo the saved channel has. */
  storedUrl: string | undefined;
  draft: LogoDraft;
  onChange: (draft: LogoDraft) => void;
  disabled?: boolean;
  /** The server's refusal of the last file, in its own words. */
  error?: string;
  /** An id for the Choose image button, for whoever sends focus to the logo. */
  chooseId?: string;
  /**
   * The logo a live channel's source names. It shows where no logo was
   * uploaded, and removing an uploaded one goes back to it.
   */
  sourceUrl?: string;
}) {
  const t = useT();
  const inputId = useId();
  const errorId = useId();
  const inputRef = useRef<HTMLInputElement>(null);
  // The chosen file's local address is released when it is replaced or the page leaves.
  const urlRef = useRef("");
  const release = () => {
    if (urlRef.current) URL.revokeObjectURL(urlRef.current);
    urlRef.current = "";
  };
  useEffect(() => release, []);
  const choose = (file: File | null) => {
    release();
    if (inputRef.current) inputRef.current.value = "";
    if (!file) return onChange(KEEP_LOGO);
    urlRef.current = typeof URL.createObjectURL === "function" ? URL.createObjectURL(file) : "";
    onChange({ kind: "upload", file, url: urlRef.current });
  };
  const message = logoTooLarge(draft) ? t("web.admin.tv.channels.logo.tooLarge") : error;
  const shown =
    logoPreviewUrl(draft, storedUrl) ?? (draft.kind === "upload" ? undefined : sourceUrl);

  return (
    <div className="flex min-w-0 flex-col gap-4 sm:flex-row sm:items-start">
      <ChannelBadge
        channel={{ name: name || "?", color: color || undefined, logo_url: shown }}
        size="xl"
      />
      <div className="min-w-0 flex-1 space-y-2.5">
        <p className="text-sm leading-none font-medium">{t("web.admin.tv.channels.logo.title")}</p>
        <p role="status" className="text-sm wrap-anywhere">
          {draft.kind === "upload" ? (
            <span dir="auto">
              {t("web.admin.tv.builder.identity.logoChosen", { file: draft.file.name })}
            </span>
          ) : draft.kind === "remove" ? (
            sourceUrl ? (
              t("web.admin.tv.channels.live.logoBack")
            ) : (
              t("web.admin.tv.builder.identity.logoRemoved")
            )
          ) : storedUrl ? (
            sourceUrl ? (
              t("web.admin.tv.channels.live.logoOverSource")
            ) : (
              t("web.admin.tv.channels.logo.current")
            )
          ) : sourceUrl ? (
            t("web.admin.tv.channels.live.logoSource")
          ) : (
            t("web.admin.tv.builder.identity.logoNone")
          )}
        </p>
        <label htmlFor={inputId} className="sr-only">
          {t("web.admin.tv.channels.logo.fileLabel")}
        </label>
        <input
          ref={inputRef}
          id={inputId}
          type="file"
          accept={TV_LOGO_ACCEPT}
          disabled={disabled}
          tabIndex={-1}
          aria-invalid={message ? true : undefined}
          aria-describedby={message ? errorId : undefined}
          className="sr-only"
          onChange={(event) => choose(event.target.files?.[0] ?? null)}
        />
        <div className="flex flex-wrap items-center gap-2">
          <Button
            id={chooseId}
            type="button"
            variant="outline"
            size="sm"
            disabled={disabled}
            aria-describedby={message ? errorId : undefined}
            onClick={() => inputRef.current?.click()}
          >
            <ImageUp className="size-4" aria-hidden="true" />
            {t("web.admin.tv.channels.logo.choose")}
          </Button>
          {draft.kind !== "keep" ? (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={disabled}
              onClick={() => choose(null)}
            >
              {t("web.admin.tv.builder.identity.logoUndo")}
            </Button>
          ) : storedUrl ? (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={disabled}
              onClick={() => {
                release();
                onChange({ kind: "remove" });
              }}
            >
              <Trash2 className="size-4" aria-hidden="true" />
              {sourceUrl
                ? t("web.admin.tv.channels.live.useSourceLogo")
                : t("web.admin.tv.channels.logo.remove")}
            </Button>
          ) : null}
        </div>
        <p className="text-muted-foreground text-xs wrap-anywhere">
          {t("web.admin.tv.builder.identity.logoHelp")}
        </p>
        <TvFieldError id={errorId}>{message}</TvFieldError>
      </div>
    </div>
  );
}
