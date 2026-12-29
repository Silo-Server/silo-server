import { useEffect, useId, useRef, useState } from "react";
import { ImageUp } from "lucide-react";

import { TV_LOGO_ACCEPT } from "@/api/v2/adminTv";
import { OnScreenLogo } from "@/components/tv/OnScreenLogo";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Slider } from "@/components/ui/slider";
import { Switch } from "@/components/ui/switch";
import { useT, type MessageKey } from "@/i18n";
import {
  DEFAULT_ON_SCREEN_LOGO,
  risksBurnIn,
  type OnScreenLogo as Logo,
} from "@/lib/tv/onScreenLogo";
import { cn } from "@/lib/utils";

import { KEEP_LOGO, logoTooLarge, type LogoDraft } from "./logoDraft";
import { TvFieldError } from "./tvPresentation";

const CORNERS: ReadonlyArray<[Logo["corner"], MessageKey]> = [
  ["top_left", "web.admin.tv.channels.screenLogo.topLeft"],
  ["top_right", "web.admin.tv.channels.screenLogo.topRight"],
  ["bottom_left", "web.admin.tv.channels.screenLogo.bottomLeft"],
  ["bottom_right", "web.admin.tv.channels.screenLogo.bottomRight"],
];
const STYLES: ReadonlyArray<[Logo["style"], MessageKey]> = [
  ["color", "web.admin.tv.channels.screenLogo.styleColor"],
  ["white", "web.admin.tv.channels.screenLogo.styleWhite"],
];
const ANCHORS: ReadonlyArray<[Logo["anchor"], MessageKey]> = [
  ["picture", "web.admin.tv.channels.screenLogo.anchorPicture"],
  ["screen", "web.admin.tv.channels.screenLogo.anchorScreen"],
];
const EVERY_SECONDS = [0, 300, 600, 900, 1800, 3600];
const SHOW_SECONDS = [10, 20, 30, 60, 120, 300, 480];

/** The shapes the preview can show a picture in: what a corner of the picture means depends on it. */
const ASPECTS = [
  ["16:9", 16 / 9],
  ["2.39:1", 2.39],
  ["4:3", 4 / 3],
] as const;

/** A menu's amounts with the stored one among them, in order. */
const withStored = (amounts: readonly number[], stored: number) =>
  [...new Set([...amounts, stored])].sort((a, b) => a - b);

/** How the channel's logo shows over its picture, with a preview of it. */
export function OnScreenLogoPanel({
  logo,
  onChange,
  url,
  image,
  storedImage,
  onImageChange,
  imageRefusal,
  chooseId,
  refusal,
  disabled,
}: {
  /** null: it was never set, and is off. */
  logo: Logo | null;
  onChange: (logo: Logo) => void;
  /** What shows: the image for the screen, else the logo, as the page would save them. */
  url: string | undefined;
  /** What a save does to the image that shows in place of the logo. */
  image: LogoDraft;
  storedImage: string | undefined;
  onImageChange: (draft: LogoDraft) => void;
  imageRefusal: string | undefined;
  /** An id for the button that chooses it, for whoever sends focus there. */
  chooseId: string;
  /** The server's refusal of the last save. */
  refusal: string | undefined;
  disabled: boolean;
}) {
  const t = useT();
  const base = useId();
  const [aspect, setAspect] = useState<number>(ASPECTS[0][1]);
  const [bright, setBright] = useState(false);
  const shown = logo ?? { ...DEFAULT_ON_SCREEN_LOGO, enabled: false };
  // An image still to be saved, or refused, stays in sight with the logo off.
  const open = shown.enabled || image.kind !== "keep" || Boolean(imageRefusal);
  const edit = (part: Partial<Logo>) => onChange({ ...shown, ...part });
  const duration = (seconds: number) =>
    seconds % 60 === 0
      ? t("web.admin.tv.channels.guideMin.minutes", { count: seconds / 60 })
      : t("web.admin.tv.channels.screenLogo.seconds", { count: seconds });

  return (
    <section
      aria-labelledby={`${base}-title`}
      className="surface-panel grid content-start gap-4 rounded-2xl p-4 sm:p-5"
    >
      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
        <h2 id={`${base}-title`} className="text-base font-semibold">
          {t("web.admin.tv.channels.field.screenLogo")}
        </h2>
        <Label>
          <Switch
            checked={shown.enabled}
            disabled={disabled}
            onCheckedChange={(enabled) => edit({ enabled })}
          />
          {t("web.admin.tv.channels.screenLogo.enabled")}
        </Label>
        <p className="text-muted-foreground basis-full text-xs wrap-anywhere">
          {t("web.admin.tv.channels.screenLogo.help")}
        </p>
      </div>
      <TvFieldError id={`${base}-refusal`}>{refusal}</TvFieldError>
      {shown.enabled && !url ? (
        <p role="status" className="border-warning/40 bg-warning/10 rounded-xl border p-3 text-sm">
          {t("web.admin.tv.channels.screenLogo.needsLogo")}
        </p>
      ) : null}
      {open ? (
        <div className="grid gap-5 lg:grid-cols-[minmax(0,1fr)_minmax(0,1fr)]">
          <div className="min-w-0 space-y-3">
            {/* A television is 16:9 whatever it shows: the bars are part of the preview. */}
            <div
              role="img"
              aria-label={t("web.admin.tv.channels.screenLogo.preview")}
              className="relative flex aspect-video items-center justify-center overflow-hidden rounded-xl bg-black"
            >
              <div
                style={{
                  aspectRatio: aspect,
                  ...(aspect >= 16 / 9 ? { width: "100%" } : { height: "100%" }),
                }}
                className={cn(
                  "bg-linear-to-br",
                  bright
                    ? "from-sky-200 via-stone-100 to-amber-100"
                    : "from-slate-800 via-indigo-950 to-stone-900",
                )}
              />
              {url ? <OnScreenLogo logo={shown} url={url} up pictureAspect={aspect} /> : null}
            </div>
            <div className="flex flex-wrap items-center gap-x-5 gap-y-2">
              <div
                role="group"
                aria-label={t("web.admin.tv.channels.screenLogo.previewShape")}
                className="flex gap-1.5"
              >
                {ASPECTS.map(([name, value]) => (
                  <Button
                    key={name}
                    type="button"
                    size="sm"
                    variant={aspect === value ? "secondary" : "ghost"}
                    aria-pressed={aspect === value}
                    onClick={() => setAspect(value)}
                  >
                    {name}
                  </Button>
                ))}
              </div>
              <Label>
                <Switch checked={bright} onCheckedChange={setBright} />
                {t("web.admin.tv.channels.screenLogo.previewBright")}
              </Label>
            </div>
          </div>
          <fieldset disabled={disabled} className="grid min-w-0 content-start gap-4 sm:grid-cols-2">
            <ScreenImageField
              draft={image}
              stored={storedImage}
              hasLogo={Boolean(url)}
              onChange={onImageChange}
              refusal={imageRefusal}
              chooseId={chooseId}
            />
            <Choice
              label={t("web.admin.tv.channels.screenLogo.corner")}
              value={shown.corner}
              options={CORNERS.map(([value, label]) => [value, t(label)])}
              onChange={(corner) => edit({ corner })}
            />
            <Choice
              label={t("web.admin.tv.channels.screenLogo.anchor")}
              value={shown.anchor}
              options={ANCHORS.map(([value, label]) => [value, t(label)])}
              help={
                shown.anchor === "picture"
                  ? t("web.admin.tv.channels.screenLogo.anchorPictureHelp")
                  : t("web.admin.tv.channels.screenLogo.anchorScreenHelp")
              }
              onChange={(anchor) => edit({ anchor })}
            />
            <Amount
              label={t("web.admin.tv.channels.screenLogo.size")}
              value={shown.width_percent}
              min={4}
              max={20}
              disabled={disabled}
              onChange={(width_percent) => edit({ width_percent })}
            />
            <Amount
              label={t("web.admin.tv.channels.screenLogo.opacity")}
              value={shown.opacity_percent}
              min={10}
              max={100}
              step={5}
              disabled={disabled}
              onChange={(opacity_percent) => edit({ opacity_percent })}
            />
            <Amount
              label={t(
                shown.corner.endsWith("left")
                  ? "web.admin.tv.channels.screenLogo.fromLeft"
                  : "web.admin.tv.channels.screenLogo.fromRight",
              )}
              value={shown.margin_x_percent}
              min={0}
              max={20}
              disabled={disabled}
              onChange={(margin_x_percent) => edit({ margin_x_percent })}
            />
            <Amount
              label={t(
                shown.corner.startsWith("top")
                  ? "web.admin.tv.channels.screenLogo.fromTop"
                  : "web.admin.tv.channels.screenLogo.fromBottom",
              )}
              value={shown.margin_y_percent}
              min={0}
              max={20}
              disabled={disabled}
              onChange={(margin_y_percent) => edit({ margin_y_percent })}
            />
            {/* A row of its own, so how often and how long stay side by side. */}
            <div className="sm:col-span-2">
              <Choice
                label={t("web.admin.tv.channels.screenLogo.style")}
                value={shown.style}
                options={STYLES.map(([value, label]) => [value, t(label)])}
                help={
                  shown.style === "white"
                    ? t("web.admin.tv.channels.screenLogo.styleWhiteHelp")
                    : undefined
                }
                onChange={(style) => edit({ style })}
              />
            </div>
            <Choice
              label={t("web.admin.tv.channels.screenLogo.every")}
              value={String(shown.every_seconds)}
              options={withStored(EVERY_SECONDS, shown.every_seconds).map((seconds) => [
                String(seconds),
                seconds === 0
                  ? t("web.admin.tv.channels.screenLogo.always")
                  : t("web.admin.tv.channels.screenLogo.everyTime", { time: duration(seconds) }),
              ])}
              onChange={(value) => {
                const every_seconds = Number(value);
                // A showing is shorter than its period, or the server refuses both.
                const show_seconds =
                  every_seconds > 0 && shown.show_seconds >= every_seconds
                    ? DEFAULT_ON_SCREEN_LOGO.show_seconds
                    : shown.show_seconds;
                edit({ every_seconds, show_seconds });
              }}
            />
            {shown.every_seconds > 0 ? (
              <Choice
                label={t("web.admin.tv.channels.screenLogo.show")}
                value={String(shown.show_seconds)}
                options={withStored(SHOW_SECONDS, shown.show_seconds)
                  .filter((seconds) => seconds < shown.every_seconds)
                  .map((seconds) => [String(seconds), duration(seconds)])}
                onChange={(value) => edit({ show_seconds: Number(value) })}
              />
            ) : null}
            {/* A logo that never leaves is there on tuning in as well. */}
            {shown.every_seconds > 0 ? (
              <div className="space-y-1.5 sm:col-span-2">
                <Label>
                  <Switch
                    checked={shown.show_on_tune}
                    disabled={disabled}
                    aria-describedby={`${base}-tune`}
                    onCheckedChange={(show_on_tune) => edit({ show_on_tune })}
                  />
                  {t("web.admin.tv.channels.screenLogo.onTune")}
                </Label>
                <p id={`${base}-tune`} className="text-muted-foreground text-xs">
                  {t("web.admin.tv.channels.screenLogo.onTuneHelp")}
                </p>
              </div>
            ) : null}
            <div className="space-y-1.5 sm:col-span-2">
              <Label>
                <Switch
                  checked={shown.avoid_credits}
                  disabled={disabled}
                  aria-describedby={`${base}-credits`}
                  onCheckedChange={(avoid_credits) => edit({ avoid_credits })}
                />
                {t("web.admin.tv.channels.screenLogo.avoidCredits")}
              </Label>
              <p id={`${base}-credits`} className="text-muted-foreground text-xs">
                {t("web.admin.tv.channels.screenLogo.avoidCreditsHelp")}
              </p>
            </div>
            {risksBurnIn(shown) ? (
              <p role="status" className="text-warning text-sm sm:col-span-2">
                {t("web.admin.tv.channels.screenLogo.burnIn")}
              </p>
            ) : null}
          </fieldset>
        </div>
      ) : null}
    </section>
  );
}

/** Which image shows: the channel's logo, or one uploaded for the screen. */
function ScreenImageField({
  draft,
  stored,
  hasLogo,
  onChange,
  refusal,
  chooseId,
}: {
  draft: LogoDraft;
  stored: string | undefined;
  /** Whether the channel has a logo to show without an image of its own here. */
  hasLogo: boolean;
  onChange: (draft: LogoDraft) => void;
  refusal: string | undefined;
  chooseId: string;
}) {
  const t = useT();
  const id = useId();
  const input = useRef<HTMLInputElement>(null);
  const url = useRef("");
  const release = () => {
    if (url.current) URL.revokeObjectURL(url.current);
    url.current = "";
  };
  useEffect(() => release, []);
  // The chosen file's address is dropped once nothing shows it: replaced, saved or undone.
  useEffect(() => {
    if (draft.kind !== "upload") release();
  }, [draft.kind]);
  const own = draft.kind === "upload" || (draft.kind === "keep" && Boolean(stored));
  const problem = logoTooLarge(draft) ? t("web.admin.tv.channels.logo.tooLarge") : refusal;
  return (
    <div className="min-w-0 space-y-2 sm:col-span-2">
      <p className="text-sm leading-none font-medium">
        {t("web.admin.tv.channels.screenLogo.image")}
      </p>
      <p role="status" className="text-muted-foreground text-sm wrap-anywhere">
        {draft.kind === "upload" ? (
          <span dir="auto">
            {t("web.admin.tv.builder.identity.logoChosen", { file: draft.file.name })}
          </span>
        ) : own ? (
          t("web.admin.tv.channels.screenLogo.imageOwn")
        ) : hasLogo ? (
          t("web.admin.tv.channels.screenLogo.imageLogo")
        ) : null}
      </p>
      <input
        ref={input}
        id={id}
        type="file"
        accept={TV_LOGO_ACCEPT}
        tabIndex={-1}
        aria-label={t("web.admin.tv.channels.screenLogo.imageChoose")}
        className="sr-only"
        onChange={(event) => {
          const file = event.target.files?.[0];
          event.target.value = "";
          if (!file) return;
          release();
          url.current = typeof URL.createObjectURL === "function" ? URL.createObjectURL(file) : "";
          onChange({ kind: "upload", file, url: url.current });
        }}
      />
      <div className="flex flex-wrap gap-2">
        <Button
          id={chooseId}
          type="button"
          size="sm"
          variant="outline"
          aria-describedby={problem ? `${id}-help ${id}-error` : `${id}-help`}
          onClick={() => input.current?.click()}
        >
          <ImageUp className="size-4" aria-hidden="true" />
          {t("web.admin.tv.channels.screenLogo.imageChoose")}
        </Button>
        {own ? (
          <Button
            type="button"
            size="sm"
            variant="ghost"
            onClick={() => onChange(stored ? { kind: "remove" } : KEEP_LOGO)}
          >
            {t("web.admin.tv.channels.screenLogo.imageUseLogo")}
          </Button>
        ) : null}
      </div>
      <p id={`${id}-help`} className="text-muted-foreground text-xs">
        {t("web.admin.tv.channels.screenLogo.imageHelp")}
      </p>
      <TvFieldError id={`${id}-error`}>{problem}</TvFieldError>
    </div>
  );
}

function Choice<V extends string>({
  label,
  value,
  options,
  help,
  onChange,
}: {
  label: string;
  value: V;
  options: ReadonlyArray<readonly [V, string]>;
  help?: string;
  onChange: (value: V) => void;
}) {
  const id = useId();
  return (
    <div className="min-w-0 space-y-1.5">
      <Label htmlFor={id}>{label}</Label>
      <Select value={value} onValueChange={(next) => onChange(next as V)}>
        <SelectTrigger
          id={id}
          className="w-full"
          aria-describedby={help ? `${id}-help` : undefined}
        >
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {options.map(([option, text]) => (
            <SelectItem key={option} value={option}>
              {text}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {help ? (
        <p id={`${id}-help`} className="text-muted-foreground text-xs">
          {help}
        </p>
      ) : null}
    </div>
  );
}

function Amount({
  label,
  value,
  min,
  max,
  step = 1,
  disabled,
  onChange,
}: {
  label: string;
  value: number;
  min: number;
  max: number;
  step?: number;
  disabled: boolean;
  onChange: (value: number) => void;
}) {
  const t = useT();
  return (
    <div className="min-w-0 space-y-3">
      <div className="flex justify-between gap-3 text-sm leading-none font-medium">
        <span>{label}</span>
        <span className="text-muted-foreground tabular-nums">
          {t("web.admin.tv.channels.screenLogo.percent", { value })}
        </span>
      </div>
      <Slider
        value={[value]}
        min={min}
        max={max}
        step={step}
        disabled={disabled}
        thumbLabels={[label]}
        onValueChange={([next]) => {
          if (next !== undefined) onChange(next);
        }}
      />
    </div>
  );
}
