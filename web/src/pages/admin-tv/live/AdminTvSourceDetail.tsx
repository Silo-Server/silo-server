import { useEffect, useId, useRef, useState } from "react";
import { ArrowLeft } from "lucide-react";
import { Link, useNavigate, useParams } from "react-router";
import { toast } from "sonner";
import { adminTvScope, isTvEditConflict, type Guarded } from "@/api/v2/adminTv";
import {
  deleteAdminTvSource,
  getAdminTvSource,
  getAdminTvSourceRemovalDue,
  refreshAdminTvSource,
  testAdminTvSource,
  updateAdminTvSource,
  type AdminTvSource,
  type AdminTvSourceTestResult,
} from "@/api/v2/adminTvLive";
import { readableErrorText } from "@/api/v2/request";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { SaveBar } from "@/components/SaveBar";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { NewChannelsField } from "./NewChannelsField";
import { Switch } from "@/components/ui/switch";
import { useLiveAccessActive } from "@/hooks/queries/admin/liveAccess";
import { useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useHasUnsavedChanges, useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT, type MessageKey } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { DetailCard } from "@/pages/admin-users/detail/ui";

import { PanelSummary } from "../PanelSummary";
import { LoadedRecord } from "../LoadedRecord";
import {
  RefusableSection,
  ReloadNotice,
  TvFieldError,
  TvWriteError,
  type ReloadOutcome,
} from "../tvPresentation";
import { focusControl } from "../builderFocus";
import { focusHeading } from "../tvText";
import { rebase, useGuardedEditor, useSingleFlight } from "../useGuardedEditor";
import { useWarnSharedNumbers } from "../useWarnSharedNumbers";
import { TvWhoCanWatch } from "@/pages/admin-tv/access/TvWhoCanWatch";
import { WhoHasAccess } from "@/pages/admin-tv/liveAccess/WhoHasAccess";
import { AddressField } from "./AddressField";
import { RefreshEveryField } from "./detailShared";
import { FollowedGroups } from "./FollowedGroups";
import { LiveOffNotice, LiveRepeatingClipNotice, SourceSwitchConfirm } from "./LiveNotices";
import { SaveConfirm, type SaveConfirmed, type SaveQuestion } from "./SaveConfirm";
import {
  addressProblem,
  emptyAddress,
  newlyFollowed,
  sourceDetailsOf,
  sourcePatch,
  numberStartOf,
  removeDaysOf,
  streamLimitOf,
  type AddressProblem,
  type SourceDetails,
} from "./liveLogic";
import { useAdminTvGuideSources, useAdminTvSources, useRefreshJob } from "./liveQueries";
import {
  ADDRESS_FIELD,
  addressRefusal,
  counted,
  sourceHeld,
  SOURCE_DETAIL_LABEL,
  SOURCE_LOAD_TEXT,
  SOURCES_HREF,
} from "./liveText";
import { useHeldRefresh } from "./HeldRefresh";
import { RefreshPanel, TestResult } from "./RefreshPanel";
import { latestHealth } from "./sourceHealth";
import { SourceHeader } from "./SourceHeader";
import { SourceNumberingFields } from "./SourceNumberingFields";
import { useJustAdded, useStartOnce } from "./justAdded";
import { SourceChannelsPanel } from "./SourceChannelsPanel";

export default function AdminTvSourceDetail() {
  useAuth();
  const { id = "" } = useParams<{ id: string }>();
  return (
    <LoadedRecord
      key={`${adminTvScope()}:${id}`}
      read={(authority) => getAdminTvSource(id, authority)}
      listHref={SOURCES_HREF}
      text={SOURCE_LOAD_TEXT}
    >
      {(loaded) => <SourceEditor initial={loaded} />}
    </LoadedRecord>
  );
}

const NUMBERS_TEXT: Record<AdminTvSource["number_mode"], MessageKey> = {
  source: "web.admin.tv.live.field.numbersSource",
  ignore: "web.admin.tv.live.field.numbersIgnore",
  list_order: "web.admin.tv.live.field.numbersListOrder",
};
const NEW_CHANNELS_FACT: Record<AdminTvSource["new_channels"], MessageKey> = {
  off: "web.admin.tv.live.field.summary.newOff",
  on: "web.admin.tv.live.field.summary.newOn",
  groups: "web.admin.tv.live.field.summary.newGroups",
};

function SourceEditor({ initial }: { initial: Guarded<AdminTvSource> }) {
  const t = useT();
  const navigate = useNavigate();
  const active = useLiveAccessActive();
  const invalidateTv = useInvalidateAdminTv();
  const guideSources = useAdminTvGuideSources();
  const {
    editor,
    adopt,
    conflict,
    markConflict,
    error,
    fieldErrors,
    saveFailed,
    clearError,
    clearFieldError,
    busy,
    run,
    runSave,
    reload,
  } = useGuardedEditor(initial, (current) =>
    getAdminTvSource(current.value.id, current.profileContext),
  );
  const source = editor.value;
  const sources = useAdminTvSources().data;
  const listed = sources?.find((row) => row.id === source.id);
  // The status follows the server; the form keeps the record it was opened with.
  const health = latestHealth(source, sources);
  useDocumentTitle(source.name);

  const [details, setDetails] = useState(() => sourceDetailsOf(source));
  const [address, setAddress] = useState(() => emptyAddress("keep"));
  const [problem, setProblem] = useState<AddressProblem | null>(null);
  const [nameError, setNameError] = useState(false);
  const [reloaded, setReloaded] = useState<ReloadOutcome | null>(null);
  // The form and its record as of the last render, for an answer that comes later.
  const held = useRef({ details, source, etag: editor.etag });
  useEffect(() => {
    held.current = { details, source, etag: editor.etag };
  });
  const [limitError, setLimitError] = useState(false);
  const [startError, setStartError] = useState(false);
  const [daysError, setDaysError] = useState(false);
  const [askingSave, setAskingSave] = useState<SaveQuestion | null>(null);
  const [tested, setTested] = useState<AdminTvSourceTestResult | null>(null);
  const [testError, setTestError] = useState("");
  const testing = useSingleFlight();
  const addressVersion = useRef(0);
  const switching = useSingleFlight();
  // The state the admin asked to turn the source to, until they confirm it.
  const [asking, setAsking] = useState<boolean | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [deleted, setDeleted] = useState(false);
  const deletion = useSingleFlight();

  const patch = sourcePatch(details, source, address);
  // A limit that cannot be sent is still an edit: the save says what is wrong with it.
  const limitEdited =
    source.kind === "playlist" && details.streamLimit.trim() !== String(source.stream_limit);
  // So is a first number that cannot be sent, in list order.
  const startEdited =
    details.numberMode === "list_order" &&
    details.numberStart.trim() !== String(source.number_start);
  // And days that cannot be sent.
  const daysEdited = details.removeDays.trim() !== String(source.remove_unlisted_after_days);
  const dirty =
    Object.keys(patch).length > 0 ||
    address.mode !== "keep" ||
    limitEdited ||
    startEdited ||
    daysEdited;
  if (saveFailed && !dirty) clearError();
  // Saving numbers the source's channels again: the server does it at once.
  const renumbers =
    health.channel_count > 0 &&
    (patch.number_mode === "list_order" || patch.number_start !== undefined);
  // Following a group turns its channels on at once.
  const following = newlyFollowed(details, source);
  useReportUnsavedChanges(dirty && !deleted, busy);
  const guarded = useHasUnsavedChanges();
  useEffect(() => {
    if (deleted && !guarded) navigate(SOURCES_HREF, { replace: true });
  }, [deleted, guarded, navigate]);

  /**
   * Notes a write's validator at once. The next render would note it too, but
   * a read begun before the write can answer in between, and must find it moved.
   */
  const wrote = <T extends { etag: string }>(written: T) => {
    held.current = { ...held.current, etag: written.etag };
    return written;
  };

  /**
   * Carries the form over to a newer record, field by field: what the admin
   * edited stays, and every field they left alone takes the newer value, so a
   * later save does not write an old value back over someone else's change.
   */
  function carry(previous: AdminTvSource, latest: AdminTvSource, say: boolean) {
    const moved = rebase(held.current.details, sourceDetailsOf(previous), sourceDetailsOf(latest));
    setDetails(moved.next);
    const named = (keys: (keyof SourceDetails)[]) => keys.map((key) => t(SOURCE_DETAIL_LABEL[key]));
    if (say || moved.updated.length > 0 || moved.overwrites.length > 0)
      setReloaded({
        updated: named(moved.updated),
        kept: named(moved.kept),
        overwrites: named(moved.overwrites),
      });
  }

  /** Reads the source again after a refresh; the form is carried over to what was read. */
  async function reread() {
    try {
      const asked = editor.etag;
      const latest = await getAdminTvSource(source.id, editor.profileContext);
      // A write that landed meanwhile is newer than this read: the read is dropped.
      if (held.current.etag !== asked) return;
      // What the form holds when the answer arrives, not when it was asked for:
      // the inputs stay usable meanwhile.
      carry(held.current.source, latest.value, false);
      adopt(latest);
    } finally {
      void invalidateTv();
    }
  }
  const {
    state: refresh,
    refresh: startRefresh,
    running: refreshing,
  } = useRefreshJob(
    (force) => refreshAdminTvSource(source.id, editor.profileContext, force),
    reread,
  );
  // A source just added has no channels until it is read: that is not left to
  // the administrator.
  const justAdded = useJustAdded();
  useStartOnce(justAdded && source.status === "never_refreshed", () => void startRefresh());
  // A changed address invalidates the old channels' locators. The server
  // starts its own refresh even with no schedule. Pick up the result from
  // the source list only for the configuration this editor still holds.
  const replacing =
    source.enabled &&
    source.config_present &&
    source.status === "never_refreshed" &&
    source.channel_count > 0;
  useEffect(() => {
    if (
      !replacing ||
      refreshing ||
      !listed ||
      listed.etag !== editor.etag ||
      listed.status === "never_refreshed"
    )
      return;
    adopt({ ...editor, value: listed });
  }, [adopt, editor, listed, refreshing, replacing]);

  const heldRefresh = useHeldRefresh(
    sourceHeld(health),
    false,
    () => void startRefresh(true),
    refreshing,
    source.remove_unlisted_after_days,
  );

  const nameId = useId();
  const limitId = useId();
  const startId = useId();
  const daysId = useId();
  const heavyId = useId();
  const kindsId = useId();
  const refreshId = useId();
  const addressId = useId();
  const statusHeading = useId();
  const detailsHeading = useId();
  const channelsHeading = useId();

  /**
   * Saves the details. A save that numbers the source's channels again
   * (list order turned on, or a new first number, on a source with
   * channels), or that lowers the removal window so that channels the
   * source no longer lists become due, is asked about first, unless
   * `confirmed` says it was.
   */
  async function save(confirmed: SaveConfirmed = {}) {
    const wrong = addressProblem(address);
    setProblem(wrong);
    const missingName = !details.name.trim();
    setNameError(missingName);
    const badLimit = source.kind === "playlist" && streamLimitOf(details.streamLimit) === null;
    setLimitError(badLimit);
    const badStart =
      details.numberMode === "list_order" && numberStartOf(details.numberStart) === null;
    setStartError(badStart);
    const badDays = removeDaysOf(details.removeDays) === null;
    setDaysError(badDays);
    if (missingName) return focusControl(nameId);
    if (badLimit) return focusControl(limitId);
    if (badStart) return focusControl(startId);
    if (badDays) return focusControl(daysId);
    if (wrong) return focusControl(addressId);
    if (!confirmed.renumber && renumbers) {
      const start = numberStartOf(details.numberStart) ?? source.number_start;
      return setAskingSave({ kind: "renumber", count: health.channel_count, start });
    }
    const days = patch.remove_unlisted_after_days;
    const lowerTo =
      !confirmed.lower && days !== undefined && days < source.remove_unlisted_after_days
        ? days
        : null;
    let turnedOn = 0;
    let asked = false;
    // The count a lower window asks about is read as part of the save, busy.
    const saved = await runSave(async (current) => {
      if (lowerTo !== null) {
        const count = await getAdminTvSourceRemovalDue(source.id, lowerTo, editor.profileContext);
        asked = count > 0;
        if (asked) return setAskingSave({ kind: "lower", count, days: lowerTo });
      }
      const sent = sourcePatch(details, current.value, address);
      const written = wrote(await updateAdminTvSource(current, sent));
      turnedOn = written.value.turned_on ?? 0;
      if (sent.playlist || sent.tuner) addressVersion.current += 1;
      setDetails(sourceDetailsOf(written.value));
      setAddress(emptyAddress("keep"));
      return written;
    });
    if (asked) return;
    // The lineup shows the source's name and its channels too.
    void invalidateTv();
    if (saved) {
      setReloaded(null);
      setTested(null);
      // The server's count, as written, which the page's own may not have foreseen.
      toast.success(
        turnedOn > 0
          ? t("web.admin.tv.live.detail.savedTurnedOn", counted(turnedOn))
          : t("web.admin.tv.live.detail.saved"),
      );
      focusHeading(detailsHeading);
    }
  }

  function discard() {
    clearError();
    setDetails(sourceDetailsOf(source));
    setAddress(emptyAddress("keep"));
    setProblem(null);
    setNameError(false);
    setLimitError(false);
    setStartError(false);
    setDaysError(false);
    setReloaded(null);
    focusHeading(detailsHeading);
  }

  async function reloadLatest() {
    const moved = await reload();
    if (!moved) return;
    // An address typed here is kept as it is: it is not stored anywhere to compare with.
    carry(moved.previous, moved.latest, true);
  }

  const warnShared = useWarnSharedNumbers();
  const setEnabled = (enabled: boolean) =>
    switching.run(async () => {
      const landed = await run(async (current) =>
        wrote(await updateAdminTvSource(current, { enabled })),
      );
      void invalidateTv();
      if (landed)
        toast.success(
          t(enabled ? "web.admin.tv.live.detail.turnedOn" : "web.admin.tv.live.detail.turnedOff", {
            name: source.name,
          }),
        );
      if (landed && enabled) void warnShared({ source_id: source.id }, editor.profileContext);
    });

  const test = () =>
    testing.run(async () => {
      setTestError("");
      setTested(null);
      // A test answers for the address stored when it began; one replaced meanwhile makes it moot.
      const tested = addressVersion.current;
      try {
        const result = await testAdminTvSource(source.id, editor.profileContext);
        if (addressVersion.current === tested) setTested(result);
      } catch (err) {
        if (addressVersion.current === tested)
          setTestError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      }
    });

  const remove = () =>
    deletion.run(async () => {
      setDeleteError(null);
      try {
        await deleteAdminTvSource(editor);
        void invalidateTv();
        toast.success(t("web.admin.tv.live.detail.deleted", { name: source.name }));
        setDeleted(true);
      } catch (err) {
        if (isTvEditConflict(err)) {
          setConfirmDelete(false);
          markConflict();
        } else setDeleteError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      }
    });

  const changed = [
    ...(limitEdited ||
    startEdited ||
    daysEdited ||
    Object.keys(patch).some((key) => key !== "playlist" && key !== "tuner")
      ? [t("web.admin.tv.live.detail.details")]
      : []),
    ...(address.mode !== "keep" ? [t("web.admin.tv.live.address.label")] : []),
  ];

  return (
    <div className={cn("space-y-6 pb-4 sm:pb-6", TOUCH_TARGETS)}>
      <UnsavedChangesGuard />
      <Button asChild variant="ghost" size="sm" className="-ms-2">
        <Link to={SOURCES_HREF}>
          <ArrowLeft className="size-4 rtl:rotate-180" aria-hidden="true" />
          {t("web.admin.tv.live.detail.all")}
        </Link>
      </Button>
      <SourceHeader
        source={source}
        health={health}
        locked={busy || conflict || switching.pending}
        onSwitch={setAsking}
        onDelete={() => setConfirmDelete(true)}
      />

      <LiveOffNotice />
      <LiveRepeatingClipNotice sourceId={source.id} />
      {conflict ? (
        <EditorConflict onReload={reloadLatest} message={t("web.admin.tv.live.detail.conflict")} />
      ) : null}
      <ReloadNotice outcome={conflict ? null : reloaded} />
      <TvWriteError
        error={error}
        fieldErrors={fieldErrors}
        placed={[
          "name",
          "stream_limit",
          "number_start",
          "remove_unlisted_after_days",
          ...Object.keys(fieldErrors).filter((key) => /^(playlist|tuner)/.test(key)),
        ]}
      />

      <RefreshPanel
        review={health.channel_count === 0 && health.status === "never_refreshed"}
        headingId={statusHeading}
        source={health}
        notice={
          replacing
            ? t("web.admin.tv.live.refresh.pendingAddress")
            : health.removal_stalled
              ? t("web.admin.tv.live.refresh.removalStalled")
              : undefined
        }
        facts={[
          t("web.admin.tv.live.sources.channels", counted(health.present_count)),
          ...(health.channel_count > health.present_count
            ? [
                t(
                  "web.admin.tv.live.detail.goneCount",
                  counted(health.channel_count - health.present_count),
                ),
              ]
            : []),
          t("web.admin.tv.live.sources.streamLimit", counted(health.stream_limit)),
        ]}
        refresh={refresh}
        refreshing={refreshing}
        canRefresh={source.config_present}
        held={heldRefresh.panel}
        onRefresh={() => void startRefresh()}
      />

      <RefusableSection
        className="surface-panel group rounded-2xl p-4"
        refused={Boolean(
          nameError ||
          limitError ||
          startError ||
          daysError ||
          problem ||
          Object.keys(fieldErrors).length,
        )}
      >
        <PanelSummary
          title={t("web.admin.tv.setup.sourceSettings")}
          facts={[
            t(NUMBERS_TEXT[source.number_mode]),
            t(NEW_CHANNELS_FACT[source.new_channels]),
            t("web.admin.tv.live.field.summary.remove", counted(source.remove_unlisted_after_days)),
          ]}
        />
        <div className="mt-3">
          <div className="space-y-2 p-4">
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={testing.pending || !source.config_present}
              onClick={() => void test()}
            >
              {testing.pending
                ? t("web.admin.tv.live.test.running")
                : t("web.admin.tv.live.test.run")}
            </Button>
            <p className="text-muted-foreground text-xs">{t("web.admin.tv.live.test.help")}</p>
            {tested ? <TestResult result={tested} /> : null}
            {testError ? (
              <p role="alert" className="text-destructive text-sm">
                {testError}
              </p>
            ) : null}
          </div>
          <DetailCard title={t("web.admin.tv.live.detail.details")} headingId={detailsHeading}>
            <fieldset disabled={busy} className="min-w-0 space-y-5 p-4 sm:p-5">
              <div className="min-w-0 space-y-1.5">
                <Label htmlFor={nameId}>{t("web.admin.tv.live.field.name")}</Label>
                <Input
                  id={nameId}
                  value={details.name}
                  maxLength={200}
                  required
                  className="max-w-md"
                  aria-invalid={nameError || fieldErrors.name ? true : undefined}
                  aria-describedby={nameError || fieldErrors.name ? `${nameId}-error` : undefined}
                  onChange={(event) => {
                    setNameError(false);
                    clearFieldError("name");
                    setDetails({ ...details, name: event.target.value });
                  }}
                />
                <TvFieldError id={`${nameId}-error`}>
                  {nameError ? t("web.admin.tv.live.field.nameRequired") : fieldErrors.name}
                </TvFieldError>
              </div>

              <AddressField
                value={address}
                onChange={(next) => {
                  setProblem(null);
                  clearFieldError(ADDRESS_FIELD);
                  setAddress(next);
                }}
                stored={source.config_present}
                origin={source.address_origin}
                file={source.address_file}
                files={source.kind === "playlist"}
                what={source.kind}
                problem={problem}
                refusal={addressRefusal(t, fieldErrors, address.value, source.kind)}
                inputId={addressId}
              />

              <div className="min-w-0 space-y-1.5">
                <Label htmlFor={limitId}>{t("web.admin.tv.live.field.streamLimit")}</Label>
                {source.kind === "playlist" ? (
                  <Input
                    id={limitId}
                    inputMode="numeric"
                    value={details.streamLimit}
                    className="w-24"
                    aria-invalid={limitError || fieldErrors.stream_limit ? true : undefined}
                    aria-describedby={`${limitId}-help`}
                    onChange={(event) => {
                      setLimitError(false);
                      clearFieldError("stream_limit");
                      setDetails({ ...details, streamLimit: event.target.value });
                    }}
                  />
                ) : (
                  <p id={limitId} className="text-sm">
                    {t("web.admin.tv.live.sources.streamLimit", counted(source.stream_limit))}
                  </p>
                )}
                <TvFieldError id={`${limitId}-error`}>
                  {limitError
                    ? t("web.admin.tv.live.field.streamLimitInvalid")
                    : fieldErrors.stream_limit}
                </TvFieldError>
                <p id={`${limitId}-help`} className="text-muted-foreground max-w-xl text-xs">
                  {source.kind === "playlist"
                    ? t("web.admin.tv.live.field.streamLimitHelp")
                    : t("web.admin.tv.live.field.streamLimitTunerHelp")}
                </p>
              </div>

              <RefreshEveryField
                id={refreshId}
                value={details.refreshSeconds}
                onChange={(refreshSeconds) => setDetails({ ...details, refreshSeconds })}
                help={t("web.admin.tv.live.field.refreshEveryHelp")}
              />

              <SourceNumberingFields
                mode={details.numberMode}
                startId={startId}
                start={details.numberStart}
                error={
                  startError
                    ? t("web.admin.tv.live.field.numberStartInvalid")
                    : fieldErrors.number_start
                }
                onModeChange={(numberMode) => setDetails({ ...details, numberMode })}
                onStartChange={(numberStart) => {
                  setStartError(false);
                  clearFieldError("number_start");
                  setDetails({ ...details, numberStart });
                }}
              />

              <NewChannelsField
                value={details.newChannels}
                onChange={(newChannels) =>
                  setDetails({
                    ...details,
                    newChannels,
                    // Leaving groups discards unsaved picks. Reopening starts from the saved list.
                    ...(newChannels === "groups" ? {} : { followedGroups: source.followed_groups }),
                  })
                }
              />
              {details.newChannels === "groups" ? (
                <FollowedGroups
                  sourceId={source.id}
                  followed={details.followedGroups}
                  newlyFollowed={following}
                  onChange={(followedGroups) => {
                    setDetails({ ...details, followedGroups });
                    clearFieldError("followed_groups");
                  }}
                />
              ) : null}

              <div className="min-w-0 space-y-1.5">
                <div className="flex items-center gap-3">
                  <Switch
                    id={kindsId}
                    checked={details.inferKinds}
                    aria-describedby={`${kindsId}-help`}
                    onCheckedChange={(inferKinds) => setDetails({ ...details, inferKinds })}
                  />
                  <Label htmlFor={kindsId}>{t("web.admin.tv.live.field.inferKinds")}</Label>
                </div>
                <p id={`${kindsId}-help`} className="text-muted-foreground max-w-xl text-xs">
                  {t("web.admin.tv.live.field.inferKindsHelp")}
                </p>
              </div>

              <div className="min-w-0 space-y-1.5">
                <Label htmlFor={daysId}>{t("web.admin.tv.live.field.removeUnlisted")}</Label>
                <Input
                  id={daysId}
                  inputMode="numeric"
                  value={details.removeDays}
                  className="w-32"
                  aria-invalid={
                    daysError || fieldErrors.remove_unlisted_after_days ? true : undefined
                  }
                  aria-describedby={
                    daysError || fieldErrors.remove_unlisted_after_days
                      ? `${daysId}-error ${daysId}-help`
                      : `${daysId}-help`
                  }
                  onChange={(event) => {
                    setDaysError(false);
                    clearFieldError("remove_unlisted_after_days");
                    setDetails({ ...details, removeDays: event.target.value });
                  }}
                />
                <TvFieldError id={`${daysId}-error`}>
                  {daysError
                    ? t("web.admin.tv.live.field.removeUnlistedInvalid")
                    : fieldErrors.remove_unlisted_after_days}
                </TvFieldError>
                <p id={`${daysId}-help`} className="text-muted-foreground max-w-xl text-xs">
                  {t("web.admin.tv.live.field.removeUnlistedHelp")}
                </p>
              </div>

              <div className="min-w-0 space-y-1.5">
                <div className="flex items-center gap-3">
                  <Switch
                    id={heavyId}
                    checked={details.changesHeavily}
                    aria-describedby={`${heavyId}-help`}
                    onCheckedChange={(changesHeavily) => setDetails({ ...details, changesHeavily })}
                  />
                  <Label htmlFor={heavyId}>{t("web.admin.tv.live.field.changesHeavily")}</Label>
                </div>
                <p id={`${heavyId}-help`} className="text-muted-foreground max-w-xl text-xs">
                  {t("web.admin.tv.live.field.changesHeavilyHelp")}
                </p>
              </div>
            </fieldset>
          </DetailCard>
        </div>
      </RefusableSection>

      {active ? (
        <WhoHasAccess
          asked={{ sourceId: source.id }}
          help={t("web.admin.tv.liveAccess.who.admins")}
        />
      ) : (
        <TvWhoCanWatch target={{ sourceId: source.id }} collapsed />
      )}

      <SourceChannelsPanel
        source={listed && listed.updated_at >= source.updated_at ? listed : source}
        guideSources={guideSources.data ?? []}
        channelsAdded={refresh.phase === "done" && (refresh.job.refresh?.added ?? 0) > 0}
        // Its channels are matched to the guides there are, once both are read.
        matchNow={justAdded && !refreshing && !guideSources.isFetching}
        headingId={channelsHeading}
      />

      <SaveBar
        placement="page"
        dirtyCount={changed.length}
        visible={dirty && !deleted}
        isSaving={busy}
        saveLabel={error ? t("common.tryAgain") : t("common.save")}
        canSave={!conflict}
        label={t("web.admin.tv.live.detail.saveLabel")}
        onSave={() => void save()}
        onDiscard={discard}
        message={
          conflict
            ? t("web.admin.tv.builder.save.afterReload")
            : t("web.admin.tv.builder.save.unsaved", { parts: joinList(changed) })
        }
      />

      {asking !== null ? (
        <SourceSwitchConfirm
          source={source}
          enabled={asking}
          pending={switching.pending}
          onClose={() => setAsking(null)}
          onConfirm={() => void setEnabled(asking).then(() => setAsking(null))}
        />
      ) : null}

      {heldRefresh.dialog}

      <SaveConfirm
        question={askingSave}
        busy={busy}
        onClose={() => setAskingSave(null)}
        onConfirm={(confirmed) => {
          setAskingSave(null);
          void save(confirmed);
        }}
      />

      <ConfirmDialog
        open={confirmDelete}
        onOpenChange={(open) => {
          if (deletion.running.current) return;
          setConfirmDelete(open);
          if (!open) setDeleteError(null);
        }}
        title={t("web.admin.tv.live.detail.deleteTitle", { name: source.name })}
        description={t(
          "web.admin.tv.live.detail.deleteSourceDescription",
          counted(health.channel_count),
        )}
        confirmLabel={t("web.admin.tv.live.detail.delete")}
        variant="destructive"
        irreversible
        isPending={deletion.pending || deleted}
        error={deleteError}
        className={TOUCH_TARGETS}
        onConfirm={() => void remove()}
      />
    </div>
  );
}
