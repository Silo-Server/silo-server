import { useId, type ReactNode } from "react";

import type { AdminUser, UpdateUserRequest } from "@/api/types";
import type { PolicyInheritHints } from "@/components/UserPolicyFields";
import {
  DEFAULT_LIVE_STREAM_PRIORITY,
  LiveStreamCountInput,
  LiveStreamPriorityInput,
  ReservedLiveStreamsInput,
  UNLIMITED_LIVE_STREAMS,
} from "@/components/admin/LiveStreamCountInput";
import { StreamBitrateLimitInput } from "@/components/StreamBitrateLimitInput";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { numberText, useT, type MessageKey } from "@/i18n";
import {
  PLAYBACK_QUALITY_OPTIONS,
  playbackQualityPresetFromValue,
  playbackQualityValueFromPreset,
} from "@/lib/playback-quality";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import { KeyValueRow } from "../ui";
import { EditableCard, type AccessCardProps } from "./EditableCard";
import { ChoicePolicyEdit, DefaultCustomSegment, PolicyValueRow } from "./PolicyRow";
import {
  countCustomRows,
  formatAllowed,
  formatBitrateCap,
  formatLiveCount,
  formatQuality,
  formatStreams,
  formatVideoTranscoding,
  inheritedValueText,
  parseWholeNumber,
  rowChanged,
  rowDraft,
  rowOverride,
  rowSource,
  sameVideoTranscoding,
  videoTranscodingFromEffective,
  videoTranscodingOverrides,
  withinTotal,
  allowedOptions,
  type PolicyRowKey,
  type RowDraft,
  type VideoTranscoding,
} from "./policySources";
import { useAccountCardDraft } from "./useAccountCardDraft";

const PLAYBACK_ROWS: PolicyRowKey[] = [
  "maxStreams",
  "conditionalLiveStreams",
  "videoTranscoding",
  "audioTranscoding",
  "partyGuests",
  "maxQuality",
  "remoteBitrate",
  "localBitrate",
];

const LABELS = {
  quality: "web.admin.users.detail.access.playback.maxQuality",
  streams: "web.admin.streamLimits.total",
  conditional: "web.admin.streamLimits.conditional",
  reserved: "web.admin.streamLimits.reserved",
  priority: "web.admin.streamLimits.priority",
  video: "web.admin.users.detail.access.playback.video",
  audio: "web.admin.users.detail.access.playback.audio",
  guests: "web.admin.common.policy.partyGuests",
  remote: "web.admin.users.detail.access.playback.remoteBitrate",
  local: "web.admin.users.detail.access.playback.localBitrate",
} as const satisfies Record<string, MessageKey>;

/** Where a Custom bitrate cap starts when the default is no cap. */
const CUSTOM_BITRATE_START_KBPS = 20000;

/** Video transcoding while edited: the mode and the typed count stay apart until valid. */
interface VideoDraft {
  custom: boolean;
  mode: VideoTranscoding["mode"] | null;
  maxText: string;
}

interface PlaybackDraft {
  quality: RowDraft<string>;
  streams: RowDraft<number>;
  conditional: RowDraft<number>;
  /** The account's own, as the priority is: no group sets them. */
  reserved: number;
  priority: number;
  video: VideoDraft;
  audio: RowDraft<boolean>;
  guests: RowDraft<boolean>;
  remote: RowDraft<number>;
  local: RowDraft<number>;
}

/** Quality overrides edit as the three presets the app offers. */
function canonicalQuality(value: string | null | undefined): string {
  return playbackQualityValueFromPreset(playbackQualityPresetFromValue(value));
}

function videoDraft(value: VideoTranscoding | null): VideoDraft {
  return {
    custom: value !== null,
    mode: value?.mode ?? null,
    maxText: value?.mode === "limit" ? String(value.max) : "",
  };
}

/** Null for Default, undefined while Custom is incomplete. */
function videoOverride(v: VideoDraft): VideoTranscoding | null | undefined {
  if (!v.custom) return null;
  if (v.mode === null) return undefined;
  if (v.mode !== "limit") return { mode: v.mode };
  const max = parseWholeNumber(v.maxText, 1);
  return max === null ? undefined : { mode: "limit", max };
}

function videoChanged(v: VideoDraft, saved: VideoTranscoding | null): boolean {
  const next = videoOverride(v);
  if (next === undefined) return saved !== null;
  return !sameVideoTranscoding(next, saved);
}

function toDraft(user: AdminUser): PlaybackDraft {
  // A custom row shows what applies now, which also covers an overridden
  // count under an inherited switch.
  const video =
    user.transcode_allowed === null && user.max_transcodes === null
      ? null
      : videoTranscodingFromEffective(
          user.effective_policy.transcode_allowed,
          user.effective_policy.max_transcodes,
        );
  return {
    quality: rowDraft(
      user.max_playback_quality === null ? null : canonicalQuality(user.max_playback_quality),
    ),
    streams: rowDraft(user.max_streams, user.max_streams === null ? "" : String(user.max_streams)),
    conditional: rowDraft(user.conditional_live_streams),
    reserved: user.reserved_live_streams,
    priority: user.live_stream_priority ?? DEFAULT_LIVE_STREAM_PRIORITY,
    video: videoDraft(video),
    audio: rowDraft(user.audio_transcode_allowed),
    guests: rowDraft(user.watch_party_guests_allowed),
    remote: rowDraft(user.max_remote_stream_bitrate_kbps),
    local: rowDraft(user.max_local_stream_bitrate_kbps),
  };
}

function savedVideo(base: PlaybackDraft): VideoTranscoding | null {
  return videoOverride(base.video) ?? null;
}

function changedRows(d: PlaybackDraft, base: PlaybackDraft): MessageKey[] {
  const rows: MessageKey[] = [];
  if (rowChanged(d.quality, rowOverride(base.quality) ?? null)) rows.push(LABELS.quality);
  if (rowChanged(d.streams, rowOverride(base.streams) ?? null)) rows.push(LABELS.streams);
  if (rowChanged(d.conditional, rowOverride(base.conditional) ?? null))
    rows.push(LABELS.conditional);
  if (d.reserved !== base.reserved) rows.push(LABELS.reserved);
  if (d.priority !== base.priority) rows.push(LABELS.priority);
  if (videoChanged(d.video, savedVideo(base))) rows.push(LABELS.video);
  if (rowChanged(d.audio, rowOverride(base.audio) ?? null)) rows.push(LABELS.audio);
  if (rowChanged(d.guests, rowOverride(base.guests) ?? null)) rows.push(LABELS.guests);
  if (rowChanged(d.remote, rowOverride(base.remote) ?? null)) rows.push(LABELS.remote);
  if (rowChanged(d.local, rowOverride(base.local) ?? null)) rows.push(LABELS.local);
  return rows;
}

function toBody(d: PlaybackDraft, user: AdminUser): UpdateUserRequest {
  const base = toDraft(user);
  const body: UpdateUserRequest = {};
  const set = <T,>(row: RowDraft<T>, saved: RowDraft<T>, write: (value: T | null) => void) => {
    const next = rowOverride(row);
    if (next !== undefined && rowChanged(row, rowOverride(saved) ?? null)) write(next);
  };
  set(d.quality, base.quality, (value) => (body.max_playback_quality = value));
  set(d.streams, base.streams, (value) => (body.max_streams = value));
  set(d.conditional, base.conditional, (value) => (body.conditional_live_streams = value));
  if (d.reserved !== base.reserved) body.reserved_live_streams = d.reserved;
  if (d.priority !== base.priority) body.live_stream_priority = d.priority;
  set(d.audio, base.audio, (value) => (body.audio_transcode_allowed = value));
  set(d.guests, base.guests, (value) => (body.watch_party_guests_allowed = value));
  set(d.remote, base.remote, (value) => (body.max_remote_stream_bitrate_kbps = value));
  set(d.local, base.local, (value) => (body.max_local_stream_bitrate_kbps = value));
  // The pair is sent only when this row changed, so an overridden count under
  // an inherited switch survives an unrelated save.
  const video = videoOverride(d.video);
  if (video !== undefined && videoChanged(d.video, savedVideo(base))) {
    Object.assign(body, videoTranscodingOverrides(video));
  }
  return body;
}

/** A row left Custom with nothing valid in place of a saved override can't be saved. */
function incomplete(d: PlaybackDraft, base: PlaybackDraft): boolean {
  const broken = <T,>(row: RowDraft<T>, saved: RowDraft<T>) =>
    rowOverride(row) === undefined && rowOverride(saved) !== null;
  return (
    broken(d.quality, base.quality) ||
    broken(d.streams, base.streams) ||
    broken(d.audio, base.audio) ||
    broken(d.guests, base.guests) ||
    broken(d.remote, base.remote) ||
    broken(d.local, base.local) ||
    (videoOverride(d.video) === undefined && savedVideo(base) !== null)
  );
}

function inheritedVideo(hints: PolicyInheritHints): VideoTranscoding | undefined {
  if (hints.transcode_allowed === undefined || hints.max_transcodes === undefined) return undefined;
  return videoTranscodingFromEffective(hints.transcode_allowed, hints.max_transcodes);
}

/** The quality presets as Custom choices; call it when rendering. */
function qualityOptions(): { value: string; label: string }[] {
  return PLAYBACK_QUALITY_OPTIONS.map((option) => ({
    value: playbackQualityValueFromPreset(option.value),
    label: formatQuality(playbackQualityValueFromPreset(option.value)),
  }));
}

const bold = (chunks: ReactNode[]) => (
  <strong className="text-foreground font-semibold">{chunks}</strong>
);

/** Keys quality options by preset: the "any" wire value is "", which Radix Select can't key. */
const qualityKey = (value: string) => playbackQualityPresetFromValue(value);

function RowGroupTitle({ children }: { children: ReactNode }) {
  return (
    <h3 className="border-border/50 border-t px-4 pt-4 pb-1 text-xs font-semibold first:border-t-0 sm:px-5">
      {children}
    </h3>
  );
}

/** The live streams, which count toward the total above them. */
function WithinTotal({ children }: { children: ReactNode }) {
  const t = useT();
  return (
    <div className="border-border ms-6 mb-2 border-s sm:ms-7">
      <h4 className="px-4 pt-3 pb-1 text-xs font-semibold sm:px-5">
        {t("web.admin.streamLimits.headingLive")}
      </h4>
      {children}
    </div>
  );
}

export function PlaybackCard({
  user,
  editor,
  manageable,
  available,
  libraries,
  ctx,
  hints,
}: AccessCardProps) {
  const t = useT();
  const draft = useAccountCardDraft({ id: "playback", editor, toDraft, toBody, changedRows });
  const streamsId = useId();
  const videoId = useId();
  const remoteId = useId();
  const localId = useId();
  const d = draft.draft;
  const saved = toDraft(draft.base ?? user);
  const effective = user.effective_policy;
  const custom = countCustomRows(user, PLAYBACK_ROWS);
  const changed = new Set(draft.changed);
  const setDraft = draft.setDraft;
  const reservedId = useId();
  const conditionalId = useId();
  const priorityId = useId();
  const videoDefault = inheritedVideo(hints);

  let viewDescription: string;
  if (ctx.kind === "group") {
    viewDescription =
      custom > 0
        ? t("web.admin.users.detail.access.playback.customCountGroup", {
            count: custom,
            group: ctx.name,
          })
        : t("web.admin.users.detail.access.playback.allFollowGroup", { group: ctx.name });
  } else {
    viewDescription =
      custom > 0
        ? t("web.admin.users.detail.access.playback.customCountServer", { count: custom })
        : t("web.admin.users.detail.access.playback.allFollowServer");
  }
  const editDescription =
    ctx.kind === "group"
      ? t("web.admin.users.detail.access.playback.editDescriptionGroup", {
          group: ctx.name,
          b: bold,
        })
      : t("web.admin.users.detail.access.playback.editDescriptionServer", { b: bold });
  const allowed = allowedOptions();

  // With no live stream of either kind, a priority decides nothing.
  const liveAllowed =
    d !== undefined &&
    d !== null &&
    (d.reserved !== 0 ||
      (d.conditional.custom ? d.conditional.value : hints.conditional_live_streams) !== 0);

  // The total while it is edited: what the limits under it cannot go past.
  const total = d ? (d.streams.custom ? d.streams.value : hints.max_streams) : undefined;
  const aboveTotal = (limit: number | null) =>
    limit !== null && total && limit > total
      ? t("web.admin.streamLimits.aboveTotal", { total_text: numberText(total) })
      : undefined;

  const videoAboveTotal =
    d?.video.mode === "limit"
      ? aboveTotal(parseWholeNumber(d.video.maxText, 1))
      : d?.video.mode === "unlimited"
        ? aboveTotal(Infinity)
        : undefined;

  function streamRow(id: string, row: RowDraft<number>, inherited: number | undefined) {
    const label = t(LABELS.streams);
    return (
      <KeyValueRow
        label={row.custom ? <Label htmlFor={id}>{label}</Label> : label}
        description={t("web.admin.streamLimits.totalHelp")}
        changed={changed.has(LABELS.streams)}
        value={
          <DefaultCustomSegment
            label={label}
            defaultText={inherited === undefined ? undefined : formatStreams(inherited)}
            custom={row.custom}
            onCustomChange={(on) =>
              // Custom starts from what the account inherits; with that
              // unknown the box starts empty and the row keeps its default.
              setDraft((prev) => ({
                ...prev,
                streams: on
                  ? {
                      custom: true,
                      value: inherited ?? null,
                      text: inherited === undefined ? "" : String(inherited),
                    }
                  : { custom: false, value: null, text: "" },
              }))
            }
          >
            <div className="flex flex-col items-end gap-1">
              <Input
                id={id}
                type="number"
                inputMode="numeric"
                min={0}
                step={1}
                className="w-24"
                value={row.text ?? ""}
                aria-invalid={row.value === null ? true : undefined}
                onChange={(event) => {
                  const text = event.target.value;
                  setDraft((prev) => ({
                    ...prev,
                    streams: { custom: true, text, value: parseWholeNumber(text, 0) },
                  }));
                }}
              />
              <span className="text-muted-foreground text-xs">
                {row.value === null
                  ? t("web.admin.users.detail.access.playback.streamsInvalid")
                  : t("web.admin.users.detail.access.playback.streamsHint")}
              </span>
            </div>
          </DefaultCustomSegment>
        }
      />
    );
  }

  function liveCountRow(row: RowDraft<number>, inherited: number | undefined) {
    const label = t(LABELS.conditional);
    const set = (conditional: RowDraft<number>) => setDraft((prev) => ({ ...prev, conditional }));
    const change = (value: number) => set({ custom: true, value });
    return (
      <KeyValueRow
        label={row.custom ? <Label htmlFor={conditionalId}>{label}</Label> : label}
        description={t("web.admin.streamLimits.conditionalHelp")}
        changed={changed.has(LABELS.conditional)}
        value={
          <DefaultCustomSegment
            label={label}
            defaultText={inherited === undefined ? undefined : formatLiveCount(inherited)}
            custom={row.custom}
            onCustomChange={(on) =>
              on ? change(inherited ?? UNLIMITED_LIVE_STREAMS) : set({ custom: false, value: null })
            }
          >
            <LiveStreamCountInput
              id={conditionalId}
              label={label}
              value={row.value ?? 0}
              onChange={change}
            />
          </DefaultCustomSegment>
        }
      />
    );
  }

  function bitrateRow(
    key: "remote" | "local",
    id: string,
    row: RowDraft<number>,
    inherited: number | undefined,
    description?: string,
  ) {
    const label = t(LABELS[key]);
    return (
      <KeyValueRow
        label={row.custom ? <Label htmlFor={id}>{label}</Label> : label}
        description={description}
        changed={changed.has(LABELS[key])}
        value={
          <DefaultCustomSegment
            label={label}
            defaultText={inherited === undefined ? undefined : formatBitrateCap(inherited)}
            custom={row.custom}
            onCustomChange={(on) =>
              setDraft((prev) => ({
                ...prev,
                // Custom starts from a real cap: the inherited one, or 20 Mbps
                // when the default is no cap (Unlimited would change nothing).
                [key]: on
                  ? { custom: true, value: inherited || CUSTOM_BITRATE_START_KBPS }
                  : { custom: false, value: null },
              }))
            }
          >
            <div className="w-full min-w-0 sm:w-auto sm:min-w-40">
              <StreamBitrateLimitInput
                key={draft.revision}
                id={id}
                label={label}
                value={row.value}
                onValueChange={(kbps) =>
                  setDraft((prev) => ({ ...prev, [key]: { custom: true, value: kbps } }))
                }
              />
            </div>
          </DefaultCustomSegment>
        }
      />
    );
  }

  return (
    <EditableCard
      id="playback"
      description={viewDescription}
      editDescription={editDescription}
      manageable={manageable}
      available={available}
      canEdit={editor !== undefined}
      invalid={d ? incomplete(d, saved) : false}
      state={draft}
    >
      {draft.editing && d ? (
        <>
          <RowGroupTitle>{t("web.admin.streamLimits.headingStreams")}</RowGroupTitle>
          {streamRow(streamsId, d.streams, hints.max_streams)}
          <WithinTotal>
            {liveCountRow(d.conditional, hints.conditional_live_streams)}
            <KeyValueRow
              label={<Label htmlFor={reservedId}>{t(LABELS.reserved)}</Label>}
              description={t("web.admin.streamLimits.reservedHelp")}
              changed={changed.has(LABELS.reserved)}
              value={
                <ReservedLiveStreamsInput
                  id={reservedId}
                  value={d.reserved}
                  onChange={(reserved) => setDraft((prev) => ({ ...prev, reserved }))}
                />
              }
            />
            {liveAllowed ? (
              <KeyValueRow
                label={<Label htmlFor={priorityId}>{t(LABELS.priority)}</Label>}
                description={t("web.admin.streamLimits.priorityHelp")}
                changed={changed.has(LABELS.priority)}
                value={
                  <LiveStreamPriorityInput
                    id={priorityId}
                    value={d.priority}
                    onChange={(priority) => setDraft((prev) => ({ ...prev, priority }))}
                  />
                }
              />
            ) : null}
          </WithinTotal>
          <KeyValueRow
            label={
              d.video.custom ? <Label htmlFor={videoId}>{t(LABELS.video)}</Label> : t(LABELS.video)
            }
            changed={changed.has(LABELS.video)}
            value={
              <DefaultCustomSegment
                label={t(LABELS.video)}
                defaultText={
                  videoDefault
                    ? formatVideoTranscoding(withinTotal(videoDefault, total ?? 0))
                    : undefined
                }
                custom={d.video.custom}
                onCustomChange={(on) =>
                  setDraft((prev) => ({
                    ...prev,
                    video: videoDraft(on ? (videoDefault ?? null) : null),
                  }))
                }
              >
                <div className="flex items-center gap-2">
                  <Select
                    value={d.video.mode ?? ""}
                    onValueChange={(mode) =>
                      setDraft((prev) => ({
                        ...prev,
                        video: {
                          custom: true,
                          mode: mode as VideoTranscoding["mode"],
                          maxText:
                            mode === "limit" && prev.video.maxText === ""
                              ? "1"
                              : prev.video.maxText,
                        },
                      }))
                    }
                  >
                    <SelectTrigger id={videoId} className="w-32">
                      <SelectValue placeholder={t("web.admin.users.detail.access.choose")} />
                    </SelectTrigger>
                    <SelectContent className={TOUCH_TARGETS}>
                      <SelectItem value="off">
                        {t("web.admin.users.detail.access.value.off")}
                      </SelectItem>
                      <SelectItem value="unlimited">
                        {t("web.admin.users.detail.access.value.unlimited")}
                      </SelectItem>
                      <SelectItem value="limit">
                        {t("web.admin.users.detail.access.playback.upTo")}
                      </SelectItem>
                    </SelectContent>
                  </Select>
                  {d.video.mode === "limit" ? (
                    <Input
                      type="number"
                      inputMode="numeric"
                      min={1}
                      step={1}
                      aria-label={t("web.admin.users.detail.access.playback.videoMaxAria")}
                      className="w-20"
                      value={d.video.maxText}
                      aria-invalid={
                        parseWholeNumber(d.video.maxText, 1) === null ? true : undefined
                      }
                      onChange={(event) => {
                        const maxText = event.target.value;
                        setDraft((prev) => ({ ...prev, video: { ...prev.video, maxText } }));
                      }}
                    />
                  ) : null}
                </div>
                {videoAboveTotal ? (
                  <span className="text-muted-foreground text-xs">{videoAboveTotal}</span>
                ) : null}
              </DefaultCustomSegment>
            }
          />
          <ChoicePolicyEdit
            label={t(LABELS.audio)}
            row={d.audio}
            saved={rowOverride(saved.audio) ?? null}
            inherited={hints.audio_transcode_allowed}
            options={allowed}
            onChange={(audio) => setDraft((prev) => ({ ...prev, audio }))}
          />
          <ChoicePolicyEdit
            label={t(LABELS.guests)}
            description={t("web.admin.common.policy.partyGuestsHelp")}
            row={d.guests}
            saved={rowOverride(saved.guests) ?? null}
            inherited={hints.watch_party_guests_allowed}
            options={allowed}
            onChange={(guests) => setDraft((prev) => ({ ...prev, guests }))}
          />
          <RowGroupTitle>{t("web.admin.streamLimits.headingQuality")}</RowGroupTitle>
          <ChoicePolicyEdit
            label={t(LABELS.quality)}
            row={d.quality}
            saved={rowOverride(saved.quality) ?? null}
            inherited={
              hints.max_playback_quality === undefined
                ? undefined
                : canonicalQuality(hints.max_playback_quality)
            }
            options={qualityOptions()}
            optionKey={qualityKey}
            onChange={(quality) => setDraft((prev) => ({ ...prev, quality }))}
          />
          {bitrateRow(
            "remote",
            remoteId,
            d.remote,
            hints.max_remote_stream_bitrate_kbps,
            t("web.admin.users.detail.access.playback.remoteDescription"),
          )}
          {bitrateRow("local", localId, d.local, hints.max_local_stream_bitrate_kbps)}
        </>
      ) : (
        <>
          <RowGroupTitle>{t("web.admin.streamLimits.headingStreams")}</RowGroupTitle>
          <PolicyValueRow
            label={t(LABELS.streams)}
            description={t("web.admin.streamLimits.totalHelp")}
            value={formatStreams(effective.max_streams)}
            source={rowSource(user, "maxStreams", ctx)}
            base={inheritedValueText("maxStreams", hints, ctx, libraries)}
          />
          <WithinTotal>
            <PolicyValueRow
              label={t(LABELS.conditional)}
              description={t("web.admin.streamLimits.conditionalHelp")}
              value={formatLiveCount(effective.conditional_live_streams)}
              source={rowSource(user, "conditionalLiveStreams", ctx)}
              base={inheritedValueText("conditionalLiveStreams", hints, ctx, libraries)}
            />
            <PolicyValueRow
              label={t(LABELS.reserved)}
              description={t("web.admin.streamLimits.reservedHelp")}
              value={numberText(user.reserved_live_streams)}
            />
            {user.reserved_live_streams !== 0 || effective.conditional_live_streams !== 0 ? (
              <PolicyValueRow
                label={t(LABELS.priority)}
                description={t("web.admin.streamLimits.priorityHelp")}
                value={numberText(user.live_stream_priority ?? DEFAULT_LIVE_STREAM_PRIORITY)}
              />
            ) : null}
          </WithinTotal>
          <PolicyValueRow
            label={t(LABELS.video)}
            value={formatVideoTranscoding(
              withinTotal(
                videoTranscodingFromEffective(
                  effective.transcode_allowed,
                  effective.max_transcodes,
                ),
                effective.max_streams,
              ),
            )}
            source={rowSource(user, "videoTranscoding", ctx)}
            base={inheritedValueText("videoTranscoding", hints, ctx, libraries)}
          />
          <PolicyValueRow
            label={t(LABELS.audio)}
            value={formatAllowed(effective.audio_transcode_allowed)}
            source={rowSource(user, "audioTranscoding", ctx)}
            base={inheritedValueText("audioTranscoding", hints, ctx, libraries)}
          />
          <RowGroupTitle>{t("web.admin.streamLimits.headingQuality")}</RowGroupTitle>
          <PolicyValueRow
            label={t(LABELS.quality)}
            value={formatQuality(effective.max_playback_quality)}
            source={rowSource(user, "maxQuality", ctx)}
            base={inheritedValueText("maxQuality", hints, ctx, libraries)}
          />
          <PolicyValueRow
            label={t(LABELS.guests)}
            description={t("web.admin.common.policy.partyGuestsHelp")}
            value={formatAllowed(effective.watch_party_guests_allowed)}
            source={rowSource(user, "partyGuests", ctx)}
            base={inheritedValueText("partyGuests", hints, ctx, libraries)}
          />
          <PolicyValueRow
            label={t(LABELS.remote)}
            description={t("web.admin.users.detail.access.playback.remoteDescription")}
            value={formatBitrateCap(effective.max_remote_stream_bitrate_kbps)}
            source={rowSource(user, "remoteBitrate", ctx)}
            base={inheritedValueText("remoteBitrate", hints, ctx, libraries)}
          />
          <PolicyValueRow
            label={t(LABELS.local)}
            value={formatBitrateCap(effective.max_local_stream_bitrate_kbps)}
            source={rowSource(user, "localBitrate", ctx)}
            base={inheritedValueText("localBitrate", hints, ctx, libraries)}
          />
        </>
      )}
    </EditableCard>
  );
}
