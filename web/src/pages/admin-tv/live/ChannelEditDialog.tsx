import { useId, useState, type FormEvent } from "react";

import { bulkUpdateAdminTvChannels, isTvEditConflict, tvFieldErrors } from "@/api/v2/adminTv";
import {
  putAdminTvChannelGuide,
  type AdminTvChannelGuideBody,
  type AdminTvGuideSource,
  type AdminTvSource,
  type AdminTvSourceChannel,
} from "@/api/v2/adminTvLive";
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
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useDebounce } from "@/hooks/useDebounce";
import { numberText, useT, type MessageKey } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { ProgramKindField } from "../ProgramKindField";
import { isBadChannelNumber, knownProgramKind } from "../tvDrafts";
import { TvFieldError } from "../tvPresentation";
import { useSingleFlight } from "../useGuardedEditor";
import { SUGGESTION_REASON, useGuideSuggestions } from "./guideSuggestions";
import { guidesForChannel, hasGuide, isOverrideGuide } from "./liveLogic";
import { useAdminTvGuideChannels } from "./liveQueries";
import { matchReason, matchText } from "./liveText";

type Choice = "auto" | "override" | "off";

const CHOICES: readonly Choice[] = ["auto", "override", "off"];
const CHOICE_TEXT: Record<Choice, [MessageKey, MessageKey]> = {
  auto: ["web.admin.tv.live.mapping.auto", "web.admin.tv.live.mapping.autoHelp"],
  override: ["web.admin.tv.live.mapping.pick", "web.admin.tv.live.mapping.pickHelp"],
  off: ["web.admin.tv.live.mapping.off", "web.admin.tv.live.mapping.offHelp"],
};

/** How long the slots are that a channel shows where it has no guide data. */
const PLACEHOLDER_CHOICES = [0, 1800, 3600, 7200, 14400] as const;
const PLACEHOLDER_TEXT: Record<number, MessageKey> = {
  0: "web.admin.tv.live.mapping.placeholder.none",
  1800: "web.admin.tv.live.mapping.placeholder.30m",
  3600: "web.admin.tv.live.mapping.placeholder.1h",
  7200: "web.admin.tv.live.mapping.placeholder.2h",
  14400: "web.admin.tv.live.mapping.placeholder.4h",
};

const choiceOf = (channel: AdminTvSourceChannel): Choice =>
  channel.guide.match === "override" ? "override" : channel.guide.match === "off" ? "off" : "auto";

/**
 * The guide inputs a channel's stored mapping shows as. A pick starts from
 * the guide source of its stored pick, or of its match while that source is
 * on, else from the first guide source that is on.
 */
const guideInputsOf = (channel: AdminTvSourceChannel, usable: readonly AdminTvGuideSource[]) => {
  const stored = channel.guide.guide_source_id;
  const keep =
    stored !== undefined &&
    (channel.guide.match === "override" || usable.some((source) => source.id === stored));
  return {
    choice: choiceOf(channel),
    guideSourceId: keep ? stored : (usable[0]?.id ?? ""),
    key: channel.guide.match === "override" ? (channel.guide.channel_key ?? "") : "",
    placeholder: channel.guide.placeholder_seconds,
  };
};

/**
 * One live channel: its name and number in the lineup, and where its guide
 * comes from. A name or a number set here stays through a refresh of the
 * source. A cleared number stays empty; the source's own is offered back.
 *
 * When the channel changed while the dialog was open, the dialog stays: it
 * reads the channel again, keeps what was typed, takes the newer value of
 * what was left alone, says what changed, and the next Save carries the newer
 * validator.
 */
export function ChannelEditDialog({
  channel,
  sourceId: channelSourceId,
  guideSources,
  numberMode = "source",
  onClose,
  onSaved,
  reread,
}: {
  channel: AdminTvSourceChannel;
  /** The channel's source: a guide that does not serve it is not offered. */
  sourceId: string;
  guideSources: readonly AdminTvGuideSource[];
  /** How the channel's source numbers it: the source's number is offered in `source` mode alone. */
  numberMode?: AdminTvSource["number_mode"];
  onClose: () => void;
  onSaved: () => void;
  /** Reads the channel again after a write found it changed; null when it is gone. */
  reread: () => Promise<AdminTvSourceChannel | null>;
}) {
  const t = useT();
  // The channel the inputs are compared with: as listed, then as last written
  // from here or read again. A rename that landed before a guide write failed
  // is not sent again, and the next write carries the validator it answered.
  const [base, setBase] = useState(channel);
  // A guide source that is off takes no pick; the one a stored pick names
  // stays listed, so the pick shows where it points, and cannot be chosen
  // again.
  const usable = guidesForChannel(guideSources, channelSourceId, base);
  const listed = guideSources.filter(
    (source) => usable.includes(source) || isOverrideGuide(base, source),
  );
  const [name, setName] = useState(channel.name);
  const [number, setNumber] = useState(channel.number ?? "");
  const [kind, setKind] = useState(() => knownProgramKind(channel.program_kind));
  const [guide, setGuide] = useState(() => guideInputsOf(channel, usable));
  const { choice, guideSourceId, key, placeholder } = guide;
  const [search, setSearch] = useState("");
  // What someone else changed while the dialog was open, named for display.
  const [changed, setChanged] = useState<string[] | null>(null);
  const [gone, setGone] = useState(false);
  const [error, setError] = useState("");
  const [refusals, setRefusals] = useState<Record<string, string>>({});
  const saving = useSingleFlight();
  const query = useDebounce(search.trim(), 250);
  const nameId = useId();
  const numberId = useId();
  const choiceName = useId();
  const keyName = useId();
  const sourceId = useId();
  const searchId = useId();
  const placeholderId = useId();

  // A guide lists thousands in name order: only a search of it is worth showing.
  const found = useAdminTvGuideChannels(
    guideSourceId,
    query,
    choice === "override" && guideSourceId !== "" && query !== "",
  );
  // Offered at once for a channel with no guide, and before a search when one is picked by hand.
  const suggesting = usable.length > 0 && (!hasGuide(base) || choice === "override");
  const suggested = useGuideSuggestions(base, suggesting);
  const guideChannels = found.data?.pages.flatMap((page) => page.items) ?? [];

  const baseNumber = base.number ?? "";
  const baseGuide = guideInputsOf(base, usable);
  const badNumber = isBadChannelNumber(number, baseNumber, base.source_number);
  /** Another guide or guide channel: what was refused of the one before is dealt with. */
  const pickGuide = (next: Partial<typeof guide>) => {
    setError("");
    setRefusals({ ...refusals, guide_source_id: "" });
    setGuide({ ...guide, ...next });
  };
  const numberError = badNumber ? t("web.admin.tv.channels.field.numberInvalid") : refusals.number;
  const baseKind = knownProgramKind(base.program_kind);
  const identityChanged =
    name.trim() !== base.name || number.trim() !== baseNumber || kind !== baseKind;
  const mappingChanged =
    choice !== baseGuide.choice ||
    (choice === "override" && (key !== baseGuide.key || guideSourceId !== baseGuide.guideSourceId));

  const guideChanged = mappingChanged || placeholder !== baseGuide.placeholder;

  /** After a refused write: the channel as it now is, with what was typed kept. */
  async function carryOver(previous: AdminTvSourceChannel) {
    let latest: AdminTvSourceChannel | null;
    try {
      latest = await reread();
    } catch (err) {
      setError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      return;
    }
    if (!latest) {
      setGone(true);
      return;
    }
    const latestGuide = guideInputsOf(latest, usable);
    const previousNumber = previous.number ?? "";
    setChanged([
      ...(latest.name !== previous.name ? [t("web.admin.tv.live.field.name")] : []),
      ...((latest.number ?? "") !== previousNumber ? [t("web.admin.tv.live.channel.number")] : []),
      ...(latest.program_kind !== previous.program_kind
        ? [t("web.admin.tv.channels.field.programKind")]
        : []),
      ...(JSON.stringify(latestGuide) !== JSON.stringify(baseGuide)
        ? [t("web.admin.tv.live.mapping.legend")]
        : []),
      ...(latest.enabled !== previous.enabled ? [t("web.admin.tv.live.channel.onOff")] : []),
    ]);
    // What was left alone takes the newer value; what was typed stays.
    if (name.trim() === previous.name) setName(latest.name);
    if (number.trim() === previousNumber) setNumber(latest.number ?? "");
    if (kind === knownProgramKind(previous.program_kind))
      setKind(knownProgramKind(latest.program_kind));
    // The match, source and channel key describe one choice. The placeholder
    // length can change independently, although the API writes them together.
    setGuide({
      ...(mappingChanged ? guide : latestGuide),
      placeholder: placeholder === baseGuide.placeholder ? latestGuide.placeholder : placeholder,
    });
    setBase(latest);
  }

  function submit(event: FormEvent) {
    event.preventDefault();
    if (!name.trim()) {
      setRefusals({ name: t("web.admin.tv.live.field.nameRequired") });
      document.getElementById(nameId)?.focus();
      return;
    }
    if (badNumber) return document.getElementById(numberId)?.focus();
    if (choice === "override" && !key) {
      setError(t("web.admin.tv.live.mapping.pickOne"));
      return;
    }
    void saving.run(async () => {
      setError("");
      setRefusals({});
      let current = base;
      try {
        if (identityChanged) {
          const [written] = await bulkUpdateAdminTvChannels([
            {
              id: base.channel_id,
              etag: base.etag,
              ...(name.trim() !== base.name ? { name: name.trim() } : {}),
              ...(number.trim() !== baseNumber ? { number: number.trim() || null } : {}),
              ...(kind !== baseKind ? { program_kind: kind || null } : {}),
            },
          ]);
          current = {
            ...base,
            etag: written?.etag ?? base.etag,
            name: name.trim(),
            number: number.trim() || undefined,
            program_kind: kind || undefined,
          };
          setBase(current);
        }
        if (guideChanged) {
          const body: AdminTvChannelGuideBody =
            choice === "override"
              ? { match: "override", guide_source_id: guideSourceId, channel_key: key }
              : { match: choice };
          await putAdminTvChannelGuide(current, { ...body, placeholder_seconds: placeholder });
        }
        onSaved();
      } catch (err) {
        if (isTvEditConflict(err)) {
          await carryOver(current);
          return;
        }
        setError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
        setRefusals(
          Object.fromEntries(
            Object.entries(tvFieldErrors(err)).map(([field, detail]) => [
              field.replace(/^items\[0\]\./, ""),
              detail,
            ]),
          ),
        );
      }
    });
  }

  return (
    <Dialog open onOpenChange={(open) => (open || saving.running.current ? undefined : onClose())}>
      <DialogContent className={cn("max-h-[90dvh] overflow-y-auto sm:max-w-xl", TOUCH_TARGETS)}>
        <DialogHeader>
          <DialogTitle>
            <span dir="auto">{t("web.admin.tv.live.channel.title", { name: base.name })}</span>
          </DialogTitle>
          <DialogDescription>
            {t("web.admin.tv.live.channel.description", {
              source: base.source_name ?? base.name,
            })}
          </DialogDescription>
        </DialogHeader>
        <form className="min-w-0 space-y-5" onSubmit={submit} noValidate>
          <fieldset disabled={saving.pending} className="min-w-0 space-y-5">
            <div className="grid gap-4 sm:grid-cols-[1fr_8rem]">
              <div className="space-y-1.5">
                <Label htmlFor={nameId}>{t("web.admin.tv.live.field.name")}</Label>
                <Input
                  id={nameId}
                  value={name}
                  maxLength={200}
                  aria-invalid={refusals.name ? true : undefined}
                  aria-describedby={refusals.name ? `${nameId}-error` : undefined}
                  onChange={(event) => setName(event.target.value)}
                />
                <TvFieldError id={`${nameId}-error`}>{refusals.name}</TvFieldError>
              </div>
              <div className="space-y-1.5">
                <Label htmlFor={numberId}>{t("web.admin.tv.live.channel.number")}</Label>
                <Input
                  id={numberId}
                  inputMode="decimal"
                  value={number}
                  maxLength={12}
                  aria-invalid={numberError ? true : undefined}
                  aria-describedby={numberError ? `${numberId}-error` : undefined}
                  onChange={(event) => setNumber(event.target.value)}
                />
                <TvFieldError id={`${numberId}-error`}>{numberError}</TvFieldError>
              </div>
            </div>
            {numberMode === "list_order" ? (
              <p className="text-muted-foreground -mt-3 text-xs">
                {t("web.admin.tv.live.channel.listOrderHint")}
              </p>
            ) : null}
            {numberMode === "source" &&
            base.source_number &&
            number.trim() !== base.source_number ? (
              <p className="text-muted-foreground -mt-3 flex flex-wrap items-center gap-x-2 text-xs">
                <span>
                  {t("web.admin.tv.live.channel.sourceNumber", { number: base.source_number })}
                </span>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  onClick={() => setNumber(base.source_number ?? "")}
                >
                  {t("web.admin.tv.live.channel.useSourceNumber")}
                </Button>
              </p>
            ) : null}

            <fieldset className="min-w-0 space-y-2">
              <legend className="text-sm leading-none font-medium">
                {t("web.admin.tv.live.mapping.legend")}
              </legend>
              <p className="text-muted-foreground flex flex-wrap gap-x-1.5 text-xs">
                <span>
                  {t("web.admin.tv.live.mapping.now", { how: t(matchText(base.guide.match)) })}
                </span>
                {base.guide.channel_key ? <code dir="ltr">{base.guide.channel_key}</code> : null}
              </p>
              {matchReason(base.guide.match) ? (
                <p className="text-muted-foreground text-xs">{t(matchReason(base.guide.match)!)}</p>
              ) : null}
              {suggesting && (suggested.offers.length > 0 || suggested.isPending) ? (
                <div className="border-border/70 space-y-2 rounded-xl border p-3">
                  <p className="text-sm font-medium">{t("web.admin.tv.live.suggest.heading")}</p>
                  {suggested.isPending ? (
                    <p role="status" className="text-muted-foreground text-sm">
                      {t("common.loading")}
                    </p>
                  ) : (
                    <ul className="border-border divide-border divide-y rounded-md border">
                      {suggested.offers.map((offer) => (
                        <GuideChannelOption
                          key={`${offer.guideSourceId}\u0000${offer.key}`}
                          group={keyName}
                          label={offer.label}
                          channelKey={offer.key}
                          note={offer.reason ? t(SUGGESTION_REASON[offer.reason]) : undefined}
                          checked={
                            choice === "override" &&
                            key === offer.key &&
                            guideSourceId === offer.guideSourceId
                          }
                          onPick={() =>
                            pickGuide({
                              choice: "override",
                              guideSourceId: offer.guideSourceId,
                              key: offer.key,
                            })
                          }
                        />
                      ))}
                    </ul>
                  )}
                </div>
              ) : null}
              {CHOICES.map((option) => (
                <label key={option} className="flex items-start gap-2.5 text-sm">
                  <input
                    type="radio"
                    name={choiceName}
                    className="accent-primary mt-0.5 size-4 shrink-0"
                    checked={choice === option}
                    disabled={option === "override" && usable.length === 0}
                    // Named by its label alone; the sentence under it is its description.
                    aria-labelledby={`${choiceName}-${option}-label`}
                    aria-describedby={`${choiceName}-${option}`}
                    onChange={() => pickGuide({ choice: option })}
                  />
                  <span className="min-w-0">
                    <span id={`${choiceName}-${option}-label`} className="font-medium">
                      {t(CHOICE_TEXT[option][0])}
                    </span>
                    <span
                      id={`${choiceName}-${option}`}
                      className="text-muted-foreground block text-xs"
                    >
                      {option === "override" && usable.length === 0
                        ? t(
                            guideSources.some((source) => source.enabled)
                              ? "web.admin.tv.live.mapping.noServingGuide"
                              : "web.admin.tv.live.mapping.noGuideSources",
                          )
                        : t(CHOICE_TEXT[option][1])}
                    </span>
                  </span>
                </label>
              ))}
              <p className="text-muted-foreground text-xs">
                {t("web.admin.tv.live.mapping.timing")}
              </p>
            </fieldset>

            {choice === "override" ? (
              <div className="border-border/70 space-y-3 rounded-xl border p-3">
                {suggested.isPending || suggested.isError || suggested.offers.length > 0 ? null : (
                  <p className="text-muted-foreground text-sm">
                    {t("web.admin.tv.live.suggest.none")}
                  </p>
                )}
                <div className="grid gap-3 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <Label htmlFor={sourceId}>{t("web.admin.tv.live.mapping.source")}</Label>
                    <Select
                      value={guideSourceId}
                      onValueChange={(next) => pickGuide({ guideSourceId: next, key: "" })}
                    >
                      <SelectTrigger
                        id={sourceId}
                        className="w-full"
                        aria-invalid={refusals.guide_source_id ? true : undefined}
                        aria-describedby={
                          refusals.guide_source_id ? `${sourceId}-error` : undefined
                        }
                      >
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent className={TOUCH_TARGETS}>
                        {listed.map((source) => (
                          <SelectItem key={source.id} value={source.id} disabled={!source.enabled}>
                            {source.name}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                    <TvFieldError id={`${sourceId}-error`}>{refusals.guide_source_id}</TvFieldError>
                  </div>
                  <div className="space-y-1.5">
                    <Label htmlFor={searchId}>{t("web.admin.tv.live.mapping.search")}</Label>
                    <Input
                      id={searchId}
                      type="search"
                      autoComplete="off"
                      value={search}
                      placeholder={base.guide_id ?? base.name}
                      onChange={(event) => setSearch(event.target.value)}
                    />
                  </div>
                </div>
                {key ? (
                  <p className="text-sm">
                    {t("web.admin.tv.live.mapping.chosen")} <code className="text-xs">{key}</code>
                  </p>
                ) : null}
                <div aria-live="polite">
                  {query === "" ? null : found.isError ? (
                    <p role="alert" className="text-destructive text-sm">
                      {t("web.admin.tv.live.mapping.searchFailed")}
                    </p>
                  ) : found.isLoading ? (
                    <p className="text-muted-foreground text-sm">{t("common.loading")}</p>
                  ) : guideChannels.length === 0 ? (
                    <p className="text-muted-foreground text-sm">
                      {t("web.admin.tv.live.mapping.noneFound")}
                    </p>
                  ) : (
                    <ul className="border-border divide-border max-h-64 divide-y overflow-y-auto rounded-md border">
                      {guideChannels.map((guideChannel) => (
                        <GuideChannelOption
                          key={guideChannel.key}
                          group={`${keyName}-all`}
                          label={guideChannel.display_names[0] ?? guideChannel.key}
                          channelKey={guideChannel.key}
                          checked={key === guideChannel.key}
                          onPick={() => pickGuide({ key: guideChannel.key })}
                        />
                      ))}
                    </ul>
                  )}
                  {found.hasNextPage ? (
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="mt-2"
                      disabled={found.isFetchingNextPage}
                      onClick={() => void found.fetchNextPage()}
                    >
                      {t("web.admin.tv.live.mapping.more")}
                    </Button>
                  ) : null}
                </div>
              </div>
            ) : null}

            <ProgramKindField value={kind} error={refusals.program_kind} onChange={setKind} />

            <div className="space-y-1.5">
              <Label htmlFor={placeholderId}>
                {t("web.admin.tv.live.mapping.placeholder.label")}
              </Label>
              <Select
                value={String(placeholder)}
                onValueChange={(next) => setGuide({ ...guide, placeholder: Number(next) })}
              >
                <SelectTrigger id={placeholderId} className="w-56 max-w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {[...new Set([...PLACEHOLDER_CHOICES, placeholder])]
                    .sort((a, b) => a - b)
                    .map((seconds) => (
                      <SelectItem key={seconds} value={String(seconds)}>
                        {PLACEHOLDER_TEXT[seconds]
                          ? t(PLACEHOLDER_TEXT[seconds])
                          : t("web.admin.tv.live.mapping.placeholder.minutes", {
                              count: Math.round(seconds / 60),
                              count_text: numberText(Math.round(seconds / 60)),
                            })}
                      </SelectItem>
                    ))}
                </SelectContent>
              </Select>
              <p className="text-muted-foreground text-xs">
                {t("web.admin.tv.live.mapping.placeholder.help")}
              </p>
            </div>
          </fieldset>

          {gone ? (
            <p role="alert" className="text-destructive text-sm">
              {t("web.admin.tv.live.channel.gone")}
            </p>
          ) : changed ? (
            <div role="status" className="surface-panel-subtle space-y-1 rounded-xl p-3 text-sm">
              <p>{t("web.admin.tv.live.channel.changed")}</p>
              {changed.length > 0 ? (
                <p className="text-muted-foreground">
                  {t("web.admin.tv.live.channel.changedFields", { fields: joinList(changed) })}
                </p>
              ) : null}
            </div>
          ) : null}
          {error && !refusals.name && !refusals.number && !refusals.guide_source_id ? (
            <p role="alert" className="text-destructive text-sm">
              {error}
            </p>
          ) : null}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={saving.pending} onClick={onClose}>
              {t("common.cancel")}
            </Button>
            <Button
              type="submit"
              disabled={saving.pending || gone || (!identityChanged && !guideChanged)}
            >
              {saving.pending ? t("web.ui.saving") : t("common.save")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

/** One guide channel to pick, by its name and its key, with why it is suggested. */
function GuideChannelOption({
  group,
  label,
  channelKey,
  note,
  checked,
  onPick,
}: {
  group: string;
  label: string;
  channelKey: string;
  note?: string;
  checked: boolean;
  onPick: () => void;
}) {
  return (
    <li>
      <label className="hover:bg-accent flex min-h-10 cursor-pointer items-center gap-2.5 px-3 py-2 text-sm">
        <input
          type="radio"
          name={group}
          className="accent-primary size-4 shrink-0"
          checked={checked}
          onChange={onPick}
        />
        <span className="min-w-0">
          <span dir="auto" className="block truncate">
            {label}
          </span>
          <span className="text-muted-foreground flex flex-wrap gap-x-2 text-xs">
            <span dir="ltr" className="truncate">
              {channelKey}
            </span>
            {note ? <span>{note}</span> : null}
          </span>
        </span>
      </label>
    </li>
  );
}
