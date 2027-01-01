import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { ArrowLeft } from "lucide-react";
import { Link } from "react-router";
import { toast } from "sonner";

import type { AdminTvChannel, Guarded } from "@/api/v2/adminTv";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { PageHeader } from "@/components/page/PageHeader";
import { SaveBar } from "@/components/SaveBar";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { useChannelMemberships } from "./useChannelMemberships";
import { ChannelCollectionsPanel } from "./ChannelCollectionsPanel";
import { ChannelAccessPanel } from "./liveAccess/ChannelAccessPanel";
import { GuidePicker } from "./live/GuidePicker";
import { useAdminTvGuideSources, useAdminTvSourceChannelPage } from "./live/liveQueries";
import { sourceHref, matchText, SOURCES_HREF } from "./live/liveText";
import { useLiveAccessActive } from "@/hooks/queries/admin/liveAccess";
import { useAdminTvCollections, useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { ChannelColorPicker, ChannelLogoField } from "./ChannelBranding";
import { ChannelsOffConfirm } from "./live/LiveNotices";
import { useAsksBeforeOff } from "./live/turnOff";
import { KEEP_LOGO, logoTooLarge, logoWrite, rebaseLogo, type LogoDraft } from "./logoDraft";
import {
  CHANNEL_DETAIL_LABEL,
  channelDetailsOf,
  channelPatch,
  isBadChannelNumber,
  type ChannelDetails,
} from "./tvDrafts";
import {
  RefusableSection,
  ReloadNotice,
  TvFieldError,
  TvWriteError,
  type ReloadOutcome,
} from "./tvPresentation";
import { ProgramKindField } from "./ProgramKindField";
import { liveStateText } from "./tvText";
import { useChannelEditor } from "./useChannelEditor";
import { rebase, useSingleFlight } from "./useGuardedEditor";

const LIST = "/admin/live/channels";
/** The fields of a live channel this page edits; the others are the source's or not its. */
const PLACED = ["name", "number", "callsign", "program_kind", "color", "image"];

type Live = NonNullable<AdminTvChannel["live"]>;

/**
 * A live channel's page: where it comes from, and the values an
 * administrator sets over its source's (name, number, call sign, type, color and
 * logo), each of which can be given back. It plays what its source sends, so
 * it has no schedule.
 */
export function LiveChannelEditor({ initial }: { initial: Guarded<AdminTvChannel> }) {
  const t = useT();
  const invalidate = useInvalidateAdminTv();
  const {
    editor,
    conflict,
    conflictText,
    error,
    fieldErrors,
    saveFailed,
    clearError,
    clearFieldError,
    busy,
    save: saveParts,
    reload,
  } = useChannelEditor(initial);
  const channel = editor.value;
  const live = channel.live as Live;
  const active = useLiveAccessActive();
  const tvCollections = useAdminTvCollections();
  const { memberships, setMemberships, followMemberships, changes } = useChannelMemberships(
    initial.value.collection_ids,
  );
  const guides = useAdminTvGuideSources();
  const origin = useAdminTvSourceChannelPage(live.source.id, { channel_id: channel.id, limit: 1 });
  const station = origin.data?.items.find((item) => item.channel_id === channel.id);
  useDocumentTitle(channel.name);
  const [details, setDetails] = useState(() => channelDetailsOf(channel));
  const [logo, setLogo] = useState<LogoDraft>(KEEP_LOGO);
  // Whether to ask is found out before the write: the form waits for both.
  const asksBeforeOff = useAsksBeforeOff();
  const deciding = useSingleFlight();
  const [askingOff, setAskingOff] = useState(false);
  const saving = busy || deciding.pending;
  const [reloaded, setReloaded] = useState<ReloadOutcome | null>(null);
  const [nameError, setNameError] = useState(false);
  const base = useId();
  const headingId = useId();

  // The form and its record as of the last render, for an answer that comes
  // later: the inputs stay usable while a guide pick is on its way.
  const held = useRef({ channel, details, logo, followMemberships });
  useEffect(() => {
    held.current = { channel, details, logo, followMemberships };
  });

  const patch = channelPatch(details, channel);
  const dirty = Object.keys(patch).length > 0 || logo.kind !== "keep" || Boolean(changes);
  if (saveFailed && !dirty) clearError();
  useReportUnsavedChanges(dirty, saving);
  const edit = (next: Partial<ChannelDetails>, field: string) => {
    setDetails({ ...details, ...next });
    clearFieldError(field);
  };
  /** Shows a record as it is stored, with nothing unsaved. */
  const reset = (to: AdminTvChannel) => {
    followMemberships(to.collection_ids, true);
    setDetails(channelDetailsOf(to));
    setLogo(KEEP_LOGO);
    setReloaded(null);
    setNameError(false);
  };

  const badNumber = isBadChannelNumber(details.number, channel.number, channel.live?.source_number);

  async function save() {
    if (!details.name.trim()) {
      setNameError(true);
      return document.getElementById(`${base}-name`)?.focus();
    }
    if (badNumber) return document.getElementById(`${base}-number`)?.focus();
    if (logoTooLarge(logo)) return;
    // As the lists do: turning off a channel someone is watching ends their stream.
    await deciding.run(async () => {
      if (patch.enabled === false && (await asksBeforeOff([channel.id], false))) setAskingOff(true);
      else await write();
    });
  }

  async function write() {
    const saved = await saveParts(
      { patch, collections: changes, ...logoWrite(logo) },
      editor.profileContext,
      (landed, step) => {
        followMemberships(landed.value.collection_ids, step === "collections");
        if (step === "logo") setLogo(KEEP_LOGO);
      },
    );
    void invalidate();
    if (!saved) return;
    reset(saved.value);
    toast.success(t("web.admin.tv.channels.saved"));
  }

  /**
   * Reads the channel again with the admin's edits kept. What that did to the
   * form is said when the admin asked for it (`say`), or when it touched a field.
   */
  async function reread(say: boolean) {
    const previous = held.current.channel;
    const moved = await reload();
    if (!moved) return;
    const { latest } = moved;
    const form = held.current;
    const detailsNow = rebase(form.details, channelDetailsOf(previous), channelDetailsOf(latest));
    setDetails(detailsNow.next);
    const logoNow = rebaseLogo(form.logo, previous.logo_url, latest.logo_url);
    setLogo(logoNow.next);
    form.followMemberships(latest.collection_ids, false);
    const named = (part: "updated" | "kept" | "overwrites") => [
      ...detailsNow[part].map((key) => t(CHANNEL_DETAIL_LABEL[key])),
      ...(logoNow[part] ? [t("web.admin.tv.builder.save.partLogo")] : []),
    ];
    const outcome = {
      updated: named("updated"),
      kept: named("kept"),
      overwrites: named("overwrites"),
    };
    if (say || outcome.updated.length > 0 || outcome.overwrites.length > 0) setReloaded(outcome);
  }

  const nameOverridden = overriddenAfterSave(
    details.name.trim(),
    channel.name,
    live.source_name,
    live.name_overridden,
  );
  const numberText = numberNote(t, live, details.number.trim(), channel.number ?? "");

  return (
    <div className={cn("space-y-6 pb-4 sm:pb-6", TOUCH_TARGETS)}>
      <UnsavedChangesGuard />
      <Button asChild variant="ghost" size="sm" className="-ms-2">
        <Link to={LIST}>
          <ArrowLeft className="size-4 rtl:rotate-180" aria-hidden="true" />
          {t("web.admin.tv.channels.all")}
        </Link>
      </Button>
      <PageHeader
        title={<span dir="auto">{channel.name}</span>}
        eyebrow={<Badge variant="secondary">{t("web.admin.tv.channels.live.title")}</Badge>}
        subtitle={t("web.admin.tv.channels.live.help")}
      />
      {conflict ? <EditorConflict onReload={() => reread(true)} message={conflictText} /> : null}
      <ReloadNotice outcome={conflict ? null : reloaded} />
      <TvWriteError error={error} fieldErrors={fieldErrors} placed={PLACED} />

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
              disabled={saving}
              onCheckedChange={(enabled) => edit({ enabled }, "enabled")}
            />
            {t("web.admin.tv.channels.field.enabled")}
          </Label>
        </div>

        <fieldset
          disabled={saving}
          className="grid min-w-0 gap-4 sm:grid-cols-[minmax(0,1fr)_minmax(9rem,14rem)] lg:grid-cols-[minmax(0,28rem)_14rem_10rem]"
        >
          <div className="min-w-0 space-y-1.5">
            <Label htmlFor={`${base}-name`}>{t("web.admin.tv.channels.field.name")}</Label>
            <Input
              id={`${base}-name`}
              value={details.name}
              maxLength={200}
              required
              autoComplete="off"
              aria-invalid={nameError || fieldErrors.name ? true : undefined}
              onChange={(event) => {
                setNameError(false);
                edit({ name: event.target.value }, "name");
              }}
            />
            {nameOverridden && live.source_name ? (
              <Revert
                note={t("web.admin.tv.channels.live.sourceName", { name: live.source_name })}
                action={t("web.admin.tv.channels.live.useSourceName")}
                onRevert={() => edit({ name: live.source_name ?? "" }, "name")}
              />
            ) : null}
            <TvFieldError id={`${base}-name-error`}>
              {nameError ? t("web.admin.tv.channels.nameRequired") : fieldErrors.name}
            </TvFieldError>
          </div>

          <ProgramKindField
            value={details.programKind}
            error={fieldErrors.program_kind}
            onChange={(programKind) => edit({ programKind }, "program_kind")}
          />

          <div className="min-w-0 space-y-1.5">
            <Label htmlFor={`${base}-number`}>{t("web.admin.tv.channels.field.number")}</Label>
            <Input
              id={`${base}-number`}
              value={details.number}
              maxLength={16}
              inputMode="decimal"
              autoComplete="off"
              className="w-full max-w-40"
              aria-invalid={badNumber || fieldErrors.number ? true : undefined}
              aria-describedby={`${base}-number-error`}
              onChange={(event) => edit({ number: event.target.value }, "number")}
            />
            {numberText ? (
              <Revert
                note={numberText.note}
                action={numberText.action}
                onRevert={
                  numberText.to === undefined
                    ? undefined
                    : () => edit({ number: numberText.to ?? "" }, "number")
                }
              />
            ) : null}
            <TvFieldError id={`${base}-number-error`}>
              {badNumber ? t("web.admin.tv.channels.field.numberInvalid") : fieldErrors.number}
            </TvFieldError>
          </div>
        </fieldset>
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="flex min-w-0 flex-wrap items-center gap-2 text-sm">
            <span className="text-muted-foreground">{t("web.admin.tv.channels.live.source")}</span>
            <Link
              to={sourceHref(live.source.id)}
              dir="auto"
              className="min-w-0 truncate underline-offset-4 hover:underline"
            >
              {live.source.name}
            </Link>
            {liveStateText(t, live).map((text) => (
              <Badge key={text} variant="outline" className="border-warning/50 text-warning">
                {text}
              </Badge>
            ))}
          </div>
          <div className="flex flex-wrap items-center gap-3">
            <Link
              to={SOURCES_HREF + "?tab=guides"}
              className="text-sm underline underline-offset-4"
            >
              {t("web.admin.tv.live.sources.guideSources")}
            </Link>
            {station && (
              <GuidePicker
                channel={station}
                guideSources={guides.data ?? []}
                disabled={saving || dirty || conflict}
                onPicked={() => {
                  void invalidate();
                  // Read for the validator the pick moved.
                  void reread(false);
                }}
                className="mx-0 rounded-lg border px-3 py-2 text-sm"
              >
                {station.guide.match === "none"
                  ? t("web.admin.tv.setup.noGuide")
                  : t(matchText(station.guide.match))}
              </GuidePicker>
            )}
          </div>
        </div>
      </section>

      {active ? <ChannelAccessPanel channel={channel} collections={tvCollections.data} /> : null}
      <ChannelCollectionsPanel
        value={memberships}
        onChange={setMemberships}
        collections={tvCollections.data}
        loading={tvCollections.isLoading}
        failed={tvCollections.isError}
        disabled={saving}
        saved={channel.collection_ids}
        group={
          live.source_group !== undefined
            ? { source_id: live.source.id, group: live.source_group }
            : undefined
        }
      />
      <RefusableSection
        className="surface-panel rounded-2xl p-4 sm:p-5"
        refused={Boolean(fieldErrors.callsign || fieldErrors.color || fieldErrors.image)}
      >
        <summary className="cursor-pointer text-base font-semibold">
          {t("web.admin.tv.channels.live.appearance")}
        </summary>
        <fieldset disabled={saving} className="mt-5 grid min-w-0 gap-5">
          <div className="min-w-0 space-y-1.5">
            <Label htmlFor={`${base}-callsign`}>{t("web.admin.tv.channels.field.callsign")}</Label>
            <Input
              id={`${base}-callsign`}
              value={details.callsign}
              maxLength={32}
              autoComplete="off"
              className="w-full max-w-40"
              aria-invalid={fieldErrors.callsign ? true : undefined}
              onChange={(event) => edit({ callsign: event.target.value }, "callsign")}
            />
            <Revert
              note={t("web.admin.tv.channels.live.noCallsign")}
              action={
                details.callsign.trim() ? t("web.admin.tv.channels.live.clearCallsign") : undefined
              }
              onRevert={() => edit({ callsign: "" }, "callsign")}
            />
            <TvFieldError id={`${base}-callsign-error`}>{fieldErrors.callsign}</TvFieldError>
          </div>

          <div className="min-w-0 space-y-2">
            <ChannelColorPicker
              value={details.color}
              error={fieldErrors.color}
              errorId={`${base}-color-error`}
              onChange={(color) => edit({ color }, "color")}
            />
            <Revert
              note={t("web.admin.tv.channels.live.noColor")}
              action={details.color ? t("web.admin.tv.channels.live.clearColor") : undefined}
              onRevert={() => edit({ color: "" }, "color")}
            />
          </div>

          <div className="min-w-0">
            <ChannelLogoField
              name={details.name}
              color={details.color}
              storedUrl={channel.logo_url}
              sourceUrl={live.source_logo_url}
              draft={logo}
              disabled={saving}
              error={fieldErrors.image}
              onChange={(draft) => {
                setLogo(draft);
                clearFieldError("image");
              }}
            />
          </div>
        </fieldset>
      </RefusableSection>
      <SaveBar
        placement="page"
        dirtyCount={dirty ? 1 : 0}
        visible={dirty}
        isSaving={saving}
        saveLabel={error ? t("common.tryAgain") : t("common.save")}
        canSave={!conflict}
        label={t("web.admin.tv.channels.live.title")}
        onSave={() => void save()}
        onDiscard={() => {
          reset(channel);
          clearError();
        }}
        message={t("web.admin.tv.builder.save.unsaved", {
          parts: t("web.admin.tv.channels.live.title"),
        })}
      />
      {askingOff ? (
        <ChannelsOffConfirm
          count={1}
          scope={channel.id}
          among={async (ids) => ids.filter((id) => id === channel.id)}
          pending={false}
          onClose={() => setAskingOff(false)}
          onConfirm={() => {
            setAskingOff(false);
            void write();
          }}
        />
      ) : null}
    </div>
  );
}

/**
 * What the source says of the number, and how to give the number back: in
 * source mode, to the source's own number; in list order, by clearing it
 * (`to` ""), which the next refresh numbers; with the source's numbers
 * ignored there is nothing to give back to (`to` undefined). Null when the
 * number is already the source's.
 */
function numberNote(
  t: ReturnType<typeof useT>,
  live: Live,
  typed: string,
  saved: string,
): { note: string; action?: string; to?: string } | null {
  switch (live.source.number_mode) {
    case "list_order":
      // Any number typed in list order is set by hand; an empty one is list order.
      return typed && (typed !== saved || live.number_overridden)
        ? {
            note: t("web.admin.tv.channels.live.listOrder"),
            action: t("web.admin.tv.channels.live.useListOrder"),
            to: "",
          }
        : null;
    case "ignore":
      return { note: t("web.admin.tv.channels.live.ignoredNumbers") };
    default:
      return live.source_number &&
        overriddenAfterSave(typed, saved, live.source_number, live.number_overridden)
        ? {
            note: t("web.admin.tv.channels.live.sourceNumber", { number: live.source_number }),
            action: t("web.admin.tv.channels.live.useSourceNumber"),
            to: live.source_number,
          }
        : null;
  }
}

/**
 * Whether a value will stand in for the source's once saved, as the server
 * decides it: an edited value does when it differs from the source's, and an
 * untouched one keeps the flag it was saved with.
 */
function overriddenAfterSave(
  typed: string,
  saved: string,
  fromSource: string | undefined,
  overridden: boolean,
): boolean {
  return typed === saved ? overridden : typed !== (fromSource ?? typed);
}

/** A note under a field, with a button that gives the value back when there is one to give. */
function Revert({
  note,
  action,
  onRevert,
}: {
  note: ReactNode;
  action?: string;
  onRevert?: () => void;
}) {
  return (
    <p className="text-muted-foreground flex flex-wrap items-center gap-x-2 gap-y-1 text-xs">
      <span>{note}</span>
      {action && onRevert ? (
        <Button type="button" variant="outline" size="sm" className="h-7" onClick={onRevert}>
          {action}
        </Button>
      ) : null}
    </p>
  );
}
