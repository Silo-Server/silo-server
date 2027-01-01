import { useId, useRef, useState, type ReactElement } from "react";
import { useQuery } from "@tanstack/react-query";

import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type { FilterRule } from "@/api/types";
import { isTvEditConflict, tvFieldErrors } from "@/api/v2/adminTv";
import {
  previewPersonalChannel,
  savePersonalChannel,
  type PersonalCreate,
} from "@/api/v2/personalChannelEditor";
import { fetchPersonalChannel } from "@/api/v2/personalChannels";
import { readableErrorText, v2RetryDelayMs, V2ProblemError } from "@/api/v2/request";
import { StepDialog } from "@/components/calm/StepDialog";
import { Button } from "@/components/ui/button";
import { useLiveTVAvailable, useTVProfileId } from "@/hooks/queries/tv";
import { useMounted } from "@/hooks/useMounted";
import { useDebounce } from "@/hooks/useDebounce";
import { useAdminMessages, useT } from "@/i18n";
import { focusStart } from "@/pages/admin-tv/builderFocus";
import { ChannelNameField } from "@/pages/admin-tv/ChannelIdentityPanel";
import { ChannelPlayFields } from "@/pages/admin-tv/ChannelPlaysPanel";
import { SampleSchedulePane } from "@/pages/admin-tv/ChannelPreviewPane";
import { ChannelPresetDialog } from "@/pages/admin-tv/NewChannelDialog";
import { presetStart, type ChannelPreset } from "@/pages/admin-tv/channelPresets";
import {
  repeatsOneOrder,
  selectsNothing,
  unfinishedRuleCount,
  withoutGoneLibraries,
  type RuleDraft,
} from "@/pages/admin-tv/channelRule";
import { useSingleFlight } from "@/pages/admin-tv/useGuardedEditor";
import { PersonalChannelSources, DecadePicker, RuleValue } from "./PersonalChannelSources";
import { usePersonalSources } from "./usePersonalSources";
import { PersonalGenreDialog, type GenreDraft } from "./PersonalGenreDialog";
import {
  keepSubmittedCreate,
  newChannelDraft,
  personalBody,
  type ChannelDraft,
  type ChannelSeed,
} from "./personalChannelDraft";

interface Props {
  channelId?: string;
  collection?: ChannelSeed;
  onClose: () => void;
  onSaved: (id: string) => void;
}
type Start = ChannelPreset | "blank";
type Detail = Awaited<ReturnType<typeof fetchPersonalChannel>>;

export default function PersonalChannelDialog(props: Props) {
  const ready = useAdminMessages();
  const currentProfile = useTVProfileId();
  const [profile] = useState(captureProfileRequestContext);
  const mounted = useMounted();
  if (
    !ready ||
    !profile ||
    currentProfile !== profile.profileId ||
    !isCapturedProfileAuthorityActive(profile)
  )
    return null;
  return (
    <Editor
      key={props.channelId ?? props.collection?.id}
      {...props}
      profile={profile}
      onSaved={(id) => {
        if (mounted.current && isCapturedProfileAuthorityActive(profile)) props.onSaved(id);
      }}
    />
  );
}

function Editor({
  profile,
  channelId,
  collection,
  onClose,
  onSaved,
}: Props & { profile: ProfileRequestContextSnapshot }) {
  const t = useT();
  const heading = useRef<HTMLHeadingElement>(null);
  const { personal, isPending, isError, refetch } = useLiveTVAvailable();
  const canWrite = personal?.can_create === true && !isError;
  const maxBatch = canWrite && personal.can_bulk_create ? personal.max_batch_size : 0;
  const direct = !!channelId || !!collection;
  const [step, setStep] = useState<Start | "bulk" | null>(direct ? "blank" : null);
  const [drafts, setDrafts] = useState<Partial<Record<Start, ChannelDraft>>>({});
  const [genres, setGenres] = useState<GenreDraft>(() => ({
    ordering: "shuffle_shows",
    picked: new Map(),
    ids: new Map(),
  }));
  const detail = useQuery({
    queryKey: ["personalChannelEditor", profile.profileId, channelId],
    queryFn: ({ signal }) => fetchPersonalChannel(channelId!, signal),
    enabled: canWrite && !!channelId,
    gcTime: 0,
    staleTime: Infinity,
    retry: false,
  });
  // Older replicas may still serve Live without advertising personal channels.
  // Keep the draft owner mounted but replace the controls until a retry succeeds.
  const paused = !canWrite || (step === "bulk" && maxBatch <= 0);
  const fallback =
    paused || (channelId && !detail.data) ? (
      <StepDialog
        size="form"
        title={channelId ? t("web.tv.personal.editorTitle") : t("web.tv.personal.new")}
        titleRef={heading}
        onOpenFocus={() => heading.current?.focus()}
        onClose={onClose}
        description={t("web.tv.personal.scheduleHint")}
      >
        <div className="px-5 pb-5 sm:px-7">
          {(paused && !isPending) || detail.isError ? (
            <div role="alert" className="space-y-2">
              <p>
                {readableErrorText(
                  paused ? undefined : detail.error,
                  t("web.tv.personal.loadFailed"),
                )}
              </p>
              <Button
                variant="outline"
                type="button"
                onClick={paused ? refetch : () => void detail.refetch()}
              >
                {t("common.retry")}
              </Button>
            </div>
          ) : (
            <p role="status">{t("common.loading")}</p>
          )}
        </div>
      </StepDialog>
    ) : null;
  if ((!step || (channelId && !detail.data)) && fallback) return fallback;
  if (!step)
    return (
      <ChannelPresetDialog
        title={t("web.tv.personal.new")}
        onClose={onClose}
        onPick={(preset) => setStep(preset ?? "blank")}
        onBulk={maxBatch > 0 ? () => setStep("bulk") : undefined}
      />
    );
  if (step === "bulk")
    return (
      <PersonalGenreDialog
        profile={profile}
        maxBatch={maxBatch}
        paused={fallback}
        onClose={onClose}
        onSaved={onSaved}
        draft={genres}
        onBack={(draft) => {
          setGenres(draft);
          setStep(null);
        }}
      />
    );
  return (
    <ChannelForm
      key={detail.data?.etag ?? step}
      profile={profile}
      initial={drafts[step]}
      collection={collection}
      detail={detail.data}
      reload={async () => {
        await detail.refetch({ throwOnError: true });
      }}
      canPreview={!!personal?.can_preview}
      paused={fallback}
      preset={step === "blank" ? undefined : step}
      onBack={
        direct
          ? undefined
          : (draft) => {
              setDrafts({ ...drafts, [step]: draft });
              setStep(null);
            }
      }
      onClose={onClose}
      onSaved={onSaved}
    />
  );
}

function ChannelForm({
  profile,
  initial,
  collection,
  detail,
  preset,
  canPreview,
  paused,
  reload,
  onBack,
  onSaved,
  onClose,
}: Props & {
  profile: ProfileRequestContextSnapshot;
  initial?: ChannelDraft;
  detail?: Detail;
  preset?: ChannelPreset;
  canPreview: boolean;
  paused: ReactElement | null;
  reload: () => Promise<void>;
  onBack?: (draft: ChannelDraft) => void;
}) {
  const t = useT();
  const ids = { name: useId(), sources: useId(), libraries: useId(), rules: useId() };
  const [draft, setDraft] = useState(
    () => initial ?? newChannelDraft(preset, collection, detail?.channel),
  );
  const [error, setError] = useState<unknown>();
  // A lost response may have left this ID bound to the submitted rule.
  // Retry the exact create even if its source or the preview has changed.
  const [retry, setRetry] = useState<PersonalCreate>();
  const [stale, setStale] = useState(false);
  const action = useSingleFlight();
  const sources = usePersonalSources(profile, draft.rule, !paused);
  // Keep scripted rules intact on a rename, including a fixed shuffle
  // (no rotation). Only editing a schedule opts it into the builder defaults.
  const [initialRule] = useState(draft.rule);
  // The server refuses a rule that names a deleted library, so save it without.
  const rule = withoutGoneLibraries(draft.rule, sources.goneLibraries);
  const noLibraryLeft =
    sources.goneLibraries.length > 0 &&
    sources.goneLibraries.length === draft.rule.filter.library_ids.length;
  const unchanged = detail && initialRule === rule ? detail.channel.schedule_rule : undefined;
  const body = unchanged
    ? { request_id: draft.requestId, name: draft.name.trim(), schedule_rule: unchanged }
    : personalBody({ ...draft, rule });
  const edit = detail ? { id: detail.channel.id, etag: detail.etag } : undefined;
  const empty = selectsNothing(draft.rule);
  const invalidOrder = draft.rule.ordering === "collection_order" && !sources.collectionOrder;
  const incomplete = unfinishedRuleCount(draft.rule.filter) > 0;
  const valid = !!body.name && !empty && !invalidOrder && !incomplete && !noLibraryLeft;
  const fingerprint = JSON.stringify(body);
  const settled = useDebounce(fingerprint, 500) === fingerprint;
  const preview = useQuery({
    queryKey: ["tv", profile.profileId, "personalPreview", edit, fingerprint],
    queryFn: ({ signal }) => previewPersonalChannel(profile, body, edit, signal),
    enabled: !paused && !retry && canPreview && valid && settled && !stale,
    retry: (count, err) =>
      count < 2 && err instanceof V2ProblemError && [429, 503].includes(err.status),
    retryDelay: (_count, err) => v2RetryDelayMs(err, 2000),
    gcTime: 0,
    staleTime: 30_000,
  });
  // An edit or failed reload cannot repair an outdated validator.
  const conflict = stale || isTvEditConflict(preview.error);
  if (conflict && !stale) setStale(true);
  const refusals = tvFieldErrors(error);
  const nothing = preview.data?.slots.length === 0 || preview.data?.title_count === 0;
  if (paused) return paused;
  const locked = action.pending || !!retry;
  const disabled = action.pending || conflict || (!retry && (!valid || nothing));
  const change = (next: ChannelDraft) => {
    if (locked) return;
    if (!conflict) setError(undefined);
    setDraft(next);
  };
  const onChange = (rule: RuleDraft) => change({ ...draft, rule });
  const save = () =>
    action.run(async () => {
      if (disabled) return;
      setError(undefined);
      try {
        const channel = await savePersonalChannel(profile, retry ?? body, edit);
        onSaved(channel.id);
      } catch (err) {
        if (!edit) setRetry(keepSubmittedCreate(err, !!retry) ? (retry ?? body) : undefined);
        if (isTvEditConflict(err)) setStale(true);
        else setError(err);
      }
    });
  const back = onBack && !locked ? { label: t("common.back"), onClick: () => onBack(draft) } : null;
  return (
    <StepDialog
      size="form"
      onClose={() => {
        if (!action.running.current) onClose();
      }}
      onOpenFocus={() => focusStart(presetStart(preset).focus, ids)}
      back={back}
      title={detail ? t("web.tv.personal.editorTitle") : t("web.tv.personal.new")}
      description={t("web.tv.personal.scheduleHint")}
      notice={
        conflict || error ? (
          <div role="alert" className="flex flex-wrap items-center gap-2 px-5 pb-3 text-sm sm:px-7">
            {conflict ? (
              <>
                <p>{t("web.tv.personal.conflict")}</p>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={action.pending}
                  onClick={() =>
                    void action.run(async () => {
                      try {
                        await reload();
                      } catch (err) {
                        setError(err);
                      }
                    })
                  }
                >
                  {t("web.setup.features.reload")}
                </Button>
              </>
            ) : null}
            {error ? (
              <p className="text-destructive">
                {readableErrorText(error, t("web.tv.personal.saveFailed"))}
              </p>
            ) : null}
          </div>
        ) : null
      }
      actions={
        <Button type="button" disabled={disabled} onClick={() => void save()}>
          {action.pending
            ? t("web.ui.saving")
            : retry
              ? t("common.retry")
              : detail
                ? t("common.save")
                : t("web.tv.personal.make")}
        </Button>
      }
    >
      <div className="grid min-h-0 flex-1 grid-cols-1 content-start gap-4 overflow-y-auto px-5 pb-5 sm:px-7">
        <fieldset disabled={locked} className="min-w-0">
          <ChannelNameField
            id={ids.name}
            name={draft.name}
            nameError={refusals.name}
            onChange={(name) => change({ ...draft, name })}
          />
        </fieldset>
        <ChannelPlayFields
          preview={
            canPreview && !conflict ? (
              <SampleSchedulePane
                name={body.name}
                data={preview.data}
                error={preview.error}
                onRetry={() => void preview.refetch()}
                invalidOrder={invalidOrder}
                missingContent={empty || incomplete || noLibraryLeft}
              />
            ) : null
          }
          draft={draft.rule}
          onChange={onChange}
          ids={ids}
          disabled={locked}
          libraries={sources.libraries}
          goneLibraries={sources.goneLibraries}
          collectionOrder={sources.collectionOrder}
          oneFixedOrder={repeatsOneOrder(unchanged)}
          refusals={Object.fromEntries(
            Object.entries(refusals).map(([key, message]) => [
              key.replace(/^schedule_rule\./, ""),
              message,
            ]),
          )}
          renderValue={(rule, set) => personalRuleValue(profile, rule, set)}
        >
          <PersonalChannelSources
            profile={profile}
            start={preset}
            collection={collection}
            inputId={ids.sources}
            draft={draft.rule}
            sources={sources}
            onChange={onChange}
          />
        </ChannelPlayFields>
      </div>
    </StepDialog>
  );
}

function personalRuleValue(
  profile: ProfileRequestContextSnapshot,
  rule: FilterRule,
  onChange: (value: FilterRule["value"]) => void,
) {
  const kind = rule.field;
  const value = String(rule.value ?? "");
  if (kind === "decade")
    return <DecadePicker profile={profile} value={value} onChange={onChange} />;
  if (
    kind !== "genre" &&
    kind !== "studio" &&
    kind !== "actor" &&
    kind !== "director" &&
    kind !== "writer"
  )
    return null;
  return <RuleValue profile={profile} kind={kind} value={value} onChange={onChange} />;
}
