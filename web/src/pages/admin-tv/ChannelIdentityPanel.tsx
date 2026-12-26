import { useId } from "react";

import type { AdminTvChannelRef } from "@/api/v2/adminTv";
import { useQuery } from "@tanstack/react-query";

import { v2 } from "@/api/v2/request";
import { slotLength } from "@/components/tv/programText";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectLabel,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { useT, type MessageKey, type Translate } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import { ChannelColorPicker, ChannelLogoField } from "./ChannelBranding";
import type { LogoDraft } from "./logoDraft";
import { GuideMinDurationField } from "./GuideMinDurationField";
import { ProgramKindField } from "./ProgramKindField";
import {
  groupRatings,
  type ChannelDetails,
  type IdentityField,
  type RatingGroups,
} from "./tvDrafts";
import { PanelSummary } from "./PanelSummary";
import { RefusableSection, TvFieldError } from "./tvPresentation";
import { isBadChannelNumber, parseGuideMin } from "./tvDrafts";
import { COLOR_LABEL } from "./tvText";

/** The rating menu's value for "none": an empty one is not a menu item. */
const NO_RATING = "__none";
const RATING_GROUPS: ReadonlyArray<[keyof RatingGroups, MessageKey]> = [
  ["movie", "web.admin.tv.builder.identity.ratingMovies"],
  ["tv", "web.admin.tv.builder.identity.ratingTv"],
  ["other", "web.admin.tv.builder.identity.ratingOther"],
];

/** The minimum guide duration, as the closed section says it; nothing while it is being typed wrong. */
function guideMinFact(t: Translate, typed: string): string | undefined {
  const seconds = parseGuideMin(typed);
  if (seconds === null) return undefined;
  if (seconds === 0) return t("web.admin.tv.channels.guideMin.everyProgram");
  return t("web.admin.tv.builder.identity.guideMinimum", {
    duration:
      seconds % 60 === 0
        ? t("web.admin.tv.channels.guideMin.minutes", { count: seconds / 60 })
        : slotLength(0, seconds * 1000),
  });
}

/** The ids of the controls the save bar sends focus to. */
export interface IdentityIds {
  name: string;
  number: string;
  guideMin: string;
  logo: string;
}

/**
 * A channel's identity and how the guide shows it: name, number, call sign,
 * rating, color, logo, minimum guide duration, and whether it is in lineups.
 * The number of a new channel starts at the next free one the server gives; a
 * number another channel has is said at the field (a warning: two channels
 * may share a number), with the next free one a press away.
 */
export function ChannelIdentityPanel({
  children,
  details,
  onChange,
  logo,
  onLogoChange,
  storedLogoUrl,
  numberUse,
  savedNumber,
  errors,
  refusals,
  guideMinShown,
  ids,
  disabled,
}: {
  children: React.ReactNode;
  details: ChannelDetails;
  /** `field` is the server member the edit answers, whose refusal it clears. */
  onChange: (next: ChannelDetails, field: IdentityField | null) => void;
  logo: LogoDraft;
  onLogoChange: (draft: LogoDraft) => void;
  storedLogoUrl: string | undefined;
  /** What the server says of the number typed: who else has it, and the next free one. */
  numberUse: { clash: AdminTvChannelRef | undefined; next: string };
  /** The number the channel is stored with, as it is. */
  savedNumber: string | undefined;
  /** The form's own checks. */
  errors: { name?: string; guideMin?: string };
  /** The server's refusals of the last save, by the member it names. */
  refusals: Record<string, string>;
  /** Bumped when the form goes back to what is saved, so a saved duration shows by its name. */
  guideMinShown: number;
  ids: IdentityIds;
  disabled: boolean;
}) {
  const t = useT();
  const headingId = useId();
  const base = useId();
  const refusal = (key: IdentityField) => ({ id: `${base}-${key}`, text: refusals[key] });
  const { clash, next: free } = numberUse;
  // The ratings the catalog uses, for the menu; the channel's own stays listed without them.
  const known = useQuery({
    queryKey: ["admin", "tv", "knownRatings"],
    queryFn: async ({ signal }) =>
      (
        await v2("GET /api/v2/catalog/filters", {
          query: { type: "video", skip_technical: true },
          signal,
        })
      ).content_ratings,
    staleTime: 5 * 60_000,
    retry: false,
  });
  const ratings = groupRatings(known.data ?? [], details.rating);
  const badNumber = isBadChannelNumber(details.number, savedNumber);
  const numberError = badNumber
    ? t("web.admin.tv.channels.field.numberInvalid")
    : refusal("number").text;
  const nameError = errors.name ?? refusal("name").text;

  return (
    <>
      <section
        aria-labelledby={headingId}
        className="surface-panel grid content-start gap-4 rounded-2xl p-4 sm:p-5"
      >
        <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
          <h2 id={headingId} className="text-base font-semibold">
            {t("web.admin.tv.setup.basics")}
          </h2>
          <Label>
            <Switch
              checked={details.enabled}
              disabled={disabled}
              aria-describedby={`${base}-enabled-help`}
              onCheckedChange={(enabled) => onChange({ ...details, enabled }, null)}
            />
            {t("web.admin.tv.channels.field.enabled")}
          </Label>
          {/* What it does is worth the room once it is off. */}
          <p
            id={`${base}-enabled-help`}
            className={
              details.enabled ? "sr-only" : "text-muted-foreground basis-full text-xs wrap-anywhere"
            }
          >
            {t("web.admin.tv.channels.field.enabledHelp")}
          </p>
        </div>
        {/* Off while a save runs: its answer replaces the inputs, and must not
          take an edit made meanwhile with it. */}
        <fieldset
          disabled={disabled}
          className="grid min-w-0 gap-4 sm:grid-cols-[minmax(0,28rem)_10rem]"
        >
          <ChannelNameField
            id={ids.name}
            name={details.name}
            nameError={nameError}
            onChange={(name) => onChange({ ...details, name }, "name")}
          />
          <div className="min-w-0 space-y-1.5">
            <Label htmlFor={ids.number}>{t("web.admin.tv.channels.field.number")}</Label>
            <Input
              id={ids.number}
              value={details.number}
              maxLength={16}
              inputMode="decimal"
              autoComplete="off"
              aria-invalid={numberError ? true : undefined}
              aria-describedby={
                numberError ? `${base}-number-note ${refusal("number").id}` : `${base}-number-note`
              }
              onChange={(event) => onChange({ ...details, number: event.target.value }, "number")}
            />
            <div id={`${base}-number-note`} role="status" className="text-xs wrap-anywhere">
              {badNumber ? null : clash ? (
                <span className="text-warning flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span>
                    {t("web.admin.tv.builder.identity.numberClash", {
                      number: details.number.trim(),
                      name: clash.name,
                    })}
                  </span>
                  {free ? (
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="h-7"
                      onClick={() => onChange({ ...details, number: free }, "number")}
                    >
                      {t("web.admin.tv.builder.identity.useNumber", { number: free })}
                    </Button>
                  ) : null}
                </span>
              ) : !details.number.trim() && free ? (
                <span className="text-muted-foreground flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span>{t("web.admin.tv.builder.identity.noNumber")}</span>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    className="h-7"
                    onClick={() => onChange({ ...details, number: free }, "number")}
                  >
                    {t("web.admin.tv.builder.identity.useNumber", { number: free })}
                  </Button>
                </span>
              ) : null}
            </div>
            <TvFieldError id={refusal("number").id}>{numberError}</TvFieldError>
          </div>
        </fieldset>
      </section>
      {children}
      <RefusableSection
        className="surface-panel group rounded-2xl p-4 sm:p-5"
        refused={Boolean(
          refusals.program_kind ||
          errors.guideMin ||
          refusals.callsign ||
          refusals.content_rating ||
          refusals.guide_min_duration_seconds ||
          refusals.color ||
          refusals.image,
        )}
      >
        <PanelSummary
          large
          title={t("web.admin.tv.setup.appearance")}
          facts={[
            details.programKind === "none"
              ? t("web.admin.tv.channels.field.programKindNone")
              : details.programKind
                ? t(`web.tv.kind.${details.programKind}`)
                : t("web.admin.tv.builder.identity.kindAuto"),
            details.rating || t("web.admin.tv.builder.identity.ratingNone"),
            logo.kind === "upload" || (storedLogoUrl && logo.kind !== "remove")
              ? t("web.admin.tv.builder.identity.hasLogo")
              : t("web.admin.tv.builder.identity.noLogo"),
            guideMinFact(t, details.guideMin),
            details.color ? t(COLOR_LABEL[details.color]) : undefined,
            details.callsign.trim() || undefined,
          ]}
        />
        <fieldset disabled={disabled} className="mt-5 grid min-w-0 gap-5 sm:grid-cols-2">
          <ProgramKindField
            value={details.programKind}
            error={refusal("program_kind").text}
            onChange={(programKind) => onChange({ ...details, programKind }, "program_kind")}
          />
          <div className="min-w-0 space-y-1.5">
            <Label htmlFor={`${base}-callsign-input`}>
              {t("web.admin.tv.channels.field.callsign")}
            </Label>
            <Input
              id={`${base}-callsign-input`}
              value={details.callsign}
              className="max-w-56"
              maxLength={32}
              autoComplete="off"
              aria-invalid={refusal("callsign").text ? true : undefined}
              aria-describedby={refusal("callsign").text ? refusal("callsign").id : undefined}
              onChange={(event) =>
                onChange({ ...details, callsign: event.target.value }, "callsign")
              }
            />
            <TvFieldError id={refusal("callsign").id}>{refusal("callsign").text}</TvFieldError>
          </div>
          <div className="min-w-0 space-y-1.5">
            <span id={`${base}-rating-label`} className="text-sm leading-none font-medium">
              {t("web.admin.tv.channels.field.rating")}
            </span>
            <Select
              value={details.rating || NO_RATING}
              onValueChange={(rating) =>
                onChange(
                  { ...details, rating: rating === NO_RATING ? "" : rating },
                  "content_rating",
                )
              }
            >
              <SelectTrigger
                aria-labelledby={`${base}-rating-label`}
                aria-invalid={refusal("content_rating").text ? true : undefined}
                className="w-52 max-w-full"
              >
                <SelectValue />
              </SelectTrigger>
              <SelectContent className={TOUCH_TARGETS}>
                <SelectItem value={NO_RATING}>
                  {t("web.admin.tv.builder.identity.ratingNone")}
                </SelectItem>
                {RATING_GROUPS.map(([group, label]) =>
                  ratings[group].length > 0 ? (
                    <SelectGroup key={group}>
                      <SelectLabel>{t(label)}</SelectLabel>
                      {ratings[group].map((rating) => (
                        <SelectItem key={rating} value={rating}>
                          {rating}
                        </SelectItem>
                      ))}
                    </SelectGroup>
                  ) : null,
                )}
              </SelectContent>
            </Select>
            <p className="text-muted-foreground text-xs wrap-anywhere">
              {t("web.admin.tv.builder.identity.ratingHelp")}
            </p>
            <TvFieldError id={refusal("content_rating").id}>
              {refusal("content_rating").text}
            </TvFieldError>
          </div>
          <div className="min-w-0">
            <GuideMinDurationField
              key={guideMinShown}
              id={ids.guideMin}
              value={details.guideMin}
              error={errors.guideMin ?? refusal("guide_min_duration_seconds").text}
              onChange={(guideMin) =>
                onChange({ ...details, guideMin }, "guide_min_duration_seconds")
              }
            />
          </div>
          <div className="min-w-0 sm:col-span-2">
            <ChannelColorPicker
              value={details.color}
              error={refusal("color").text}
              errorId={refusal("color").id}
              onChange={(color) => onChange({ ...details, color }, "color")}
            />
          </div>
          <div className="min-w-0 sm:col-span-2">
            <ChannelLogoField
              name={details.name}
              color={details.color}
              chooseId={ids.logo}
              storedUrl={storedLogoUrl}
              draft={logo}
              disabled={disabled}
              error={refusal("image").text}
              onChange={onLogoChange}
            />
          </div>
        </fieldset>
      </RefusableSection>
    </>
  );
}

export function ChannelNameField({
  id,
  name,
  nameError,
  onChange,
}: {
  id: string;
  name: string;
  nameError?: string;
  onChange: (name: string) => void;
}) {
  const t = useT();
  return (
    <div className="min-w-0 space-y-1.5">
      <Label htmlFor={id}>{t("web.admin.tv.channels.field.name")}</Label>
      <Input
        id={id}
        value={name}
        maxLength={200}
        required
        autoComplete="off"
        aria-invalid={nameError ? true : undefined}
        aria-describedby={nameError ? `${id}-error` : undefined}
        onChange={(event) => onChange(event.target.value)}
      />
      <TvFieldError id={`${id}-error`}>{nameError}</TvFieldError>
    </div>
  );
}
