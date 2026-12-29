import { useEffect, useId, useRef, useState } from "react";
import { ArrowLeft, Trash2 } from "lucide-react";
import { Link, useNavigate, useParams } from "react-router";
import { toast } from "sonner";

import { adminTvScope, isTvEditConflict, type Guarded } from "@/api/v2/adminTv";
import {
  deleteAdminTvGuideSource,
  getAdminTvGuideSource,
  refreshAdminTvGuideSource,
  updateAdminTvGuideSource,
  type AdminTvGuideSource,
} from "@/api/v2/adminTvLive";
import { readableErrorText } from "@/api/v2/request";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { PageHeader } from "@/components/page/PageHeader";
import { SaveBar } from "@/components/SaveBar";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useAuth } from "@/hooks/useAuth";
import { useDebounce } from "@/hooks/useDebounce";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useHasUnsavedChanges, useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT, type MessageKey } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { DetailCard } from "@/pages/admin-users/detail/ui";

import { LoadedRecord } from "../LoadedRecord";
import { ReloadNotice, TvFieldError, TvWriteError, type ReloadOutcome } from "../tvPresentation";
import { focusHeading } from "../tvText";
import { rebase, useGuardedEditor, useSingleFlight } from "../useGuardedEditor";
import { AddressField } from "./AddressField";
import { RefreshEveryField } from "./detailShared";
import { GuideScopeField } from "./GuideScopeField";
import { LiveOffNotice } from "./LiveNotices";
import {
  addressProblem,
  emptyAddress,
  guideSourceDetailsOf,
  guideSourcePatch,
  servesNoSource,
  type AddressProblem,
  type GuideSourceDetails,
} from "./liveLogic";
import { useJustAdded, useStartOnce } from "./justAdded";
import {
  adminTvLiveKeys,
  useAdminTvGuideChannels,
  useAdminTvGuideSources,
  useRefreshJob,
  useRereadAfterRefresh,
} from "./liveQueries";
import {
  ADDRESS_FIELD,
  addressRefusal,
  counted,
  guideHeld,
  SCOPE_FIELD,
  scopeRefusal,
  SOURCE_LOAD_TEXT,
  SOURCES_HREF,
} from "./liveText";
import { latestHealth, lostListings } from "./sourceHealth";
import { useHeldRefresh } from "./HeldRefresh";
import { RefreshPanel } from "./RefreshPanel";

const DETAIL_LABEL: Record<keyof GuideSourceDetails, MessageKey> = {
  name: "web.admin.tv.live.field.name",
  refreshSeconds: "web.admin.tv.live.field.refreshEvery",
  scope: "web.admin.tv.live.guide.scope.legend",
};

export default function AdminTvGuideSourceDetail() {
  useAuth();
  const { id = "" } = useParams<{ id: string }>();
  return (
    <LoadedRecord
      key={`${adminTvScope()}:${id}`}
      read={(authority) => getAdminTvGuideSource(id, authority)}
      listHref={`${SOURCES_HREF}?tab=guides`}
      text={SOURCE_LOAD_TEXT}
    >
      {(loaded) => <GuideSourceEditor initial={loaded} />}
    </LoadedRecord>
  );
}

function GuideSourceEditor({ initial }: { initial: Guarded<AdminTvGuideSource> }) {
  const t = useT();
  const navigate = useNavigate();
  const invalidateTv = useInvalidateAdminTv();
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
    getAdminTvGuideSource(current.value.id, current.profileContext),
  );
  const source = editor.value;
  // The status follows the server; the form keeps the record it was opened with.
  const health = latestHealth(source, useAdminTvGuideSources().data);
  useDocumentTitle(source.name);

  const [details, setDetails] = useState(() => guideSourceDetailsOf(source));
  const [address, setAddress] = useState(() => emptyAddress("keep"));
  const [problem, setProblem] = useState<AddressProblem | null>(null);
  const [nameError, setNameError] = useState(false);
  const [scopeError, setScopeError] = useState(false);
  const [reloaded, setReloaded] = useState<ReloadOutcome | null>(null);
  // The form and its record as of the last render, for an answer that comes later.
  const held = useRef({ details, source, etag: editor.etag });
  useEffect(() => {
    held.current = { details, source, etag: editor.etag };
  });
  const switching = useSingleFlight();
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [deleted, setDeleted] = useState(false);
  const deletion = useSingleFlight();

  const patch = guideSourcePatch(details, source, address);
  const dirty = Object.keys(patch).length > 0 || address.mode !== "keep";
  if (saveFailed && !dirty) clearError();
  useReportUnsavedChanges(dirty && !deleted, busy);
  const guarded = useHasUnsavedChanges();
  useEffect(() => {
    if (deleted && !guarded) navigate(`${SOURCES_HREF}?tab=guides`, { replace: true });
  }, [deleted, guarded, navigate]);

  /**
   * Notes a write's validator at once. The next render would note it too, but
   * a read begun before the write can answer in between, and must find it moved.
   */
  const wrote = <T extends { etag: string }>(written: T) => {
    held.current = { ...held.current, etag: written.etag };
    return written;
  };

  /** Carries the form over to a newer record: edits stay, untouched fields take the newer value. */
  function carry(previous: AdminTvGuideSource, latest: AdminTvGuideSource, say: boolean) {
    const moved = rebase(
      held.current.details,
      guideSourceDetailsOf(previous),
      guideSourceDetailsOf(latest),
    );
    setDetails(moved.next);
    const named = (keys: (keyof GuideSourceDetails)[]) => keys.map((key) => t(DETAIL_LABEL[key]));
    if (say || moved.updated.length > 0 || moved.overwrites.length > 0)
      setReloaded({
        updated: named(moved.updated),
        kept: named(moved.kept),
        overwrites: named(moved.overwrites),
      });
  }

  async function reread() {
    try {
      const asked = editor.etag;
      const latest = await getAdminTvGuideSource(source.id, editor.profileContext);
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
    (force) => refreshAdminTvGuideSource(source.id, editor.profileContext, force),
    reread,
  );
  // Added just now: read at once, so that its listings are matched to channels.
  const justAdded = useJustAdded();
  useStartOnce(justAdded && source.status === "never_refreshed", () => void startRefresh());
  const heldRefresh = useHeldRefresh(
    guideHeld(health),
    true,
    () => void startRefresh(true),
    refreshing,
  );

  const nameId = useId();
  const refreshId = useId();
  const addressId = useId();
  const scopeId = useId();
  const statusHeading = useId();
  const detailsHeading = useId();
  const channelsHeading = useId();

  async function save() {
    const wrong = addressProblem(address);
    setProblem(wrong);
    const missingName = !details.name.trim();
    setNameError(missingName);
    // Refused only as a change: the sources it had can all be gone.
    const noSource = patch.source_ids?.length === 0;
    setScopeError(noSource);
    if (missingName) return document.getElementById(nameId)?.focus();
    if (wrong) return document.getElementById(addressId)?.focus();
    if (noSource) return document.getElementById(scopeId)?.focus();
    const saved = await runSave(async (current) => {
      const written = wrote(
        await updateAdminTvGuideSource(current, guideSourcePatch(details, current.value, address)),
      );
      setDetails(guideSourceDetailsOf(written.value));
      setAddress(emptyAddress("keep"));
      return written;
    });
    // Which sources it serves moves the mapped counts of the sources too.
    void invalidateTv();
    if (saved) {
      setReloaded(null);
      toast.success(t("web.admin.tv.live.detail.saved"));
      focusHeading(detailsHeading);
    }
  }

  function discard() {
    clearError();
    setDetails(guideSourceDetailsOf(source));
    setAddress(emptyAddress("keep"));
    setProblem(null);
    setNameError(false);
    setScopeError(false);
    setReloaded(null);
    focusHeading(detailsHeading);
  }

  async function reloadLatest() {
    const moved = await reload();
    if (moved) carry(moved.previous, moved.latest, true);
  }

  const setEnabled = (enabled: boolean) =>
    switching.run(async () => {
      const landed = await run(async (current) =>
        wrote(await updateAdminTvGuideSource(current, { enabled })),
      );
      void invalidateTv();
      if (landed)
        toast.success(
          t(enabled ? "web.admin.tv.live.detail.turnedOn" : "web.admin.tv.live.detail.turnedOff", {
            name: source.name,
          }),
        );
    });

  const remove = () =>
    deletion.run(async () => {
      setDeleteError(null);
      try {
        await deleteAdminTvGuideSource(editor);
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
    ...(["name", "refresh_interval_seconds", "scope"].some((key) => key in patch)
      ? [t("web.admin.tv.live.detail.details")]
      : []),
    ...(address.mode !== "keep" ? [t("web.admin.tv.live.address.label")] : []),
  ];

  return (
    <div className={cn("space-y-6 pb-4 sm:pb-6", TOUCH_TARGETS)}>
      <UnsavedChangesGuard />
      <Button asChild variant="ghost" size="sm" className="-ms-2">
        <Link to={`${SOURCES_HREF}?tab=guides`}>
          <ArrowLeft className="size-4 rtl:rotate-180" aria-hidden="true" />
          {t("web.admin.tv.live.detail.all")}
        </Link>
      </Button>
      <PageHeader
        title={<span dir="auto">{source.name}</span>}
        eyebrow={<Badge variant="secondary">{t("web.admin.tv.live.kind.guide")}</Badge>}
        subtitle={
          !source.enabled
            ? t("web.admin.tv.live.guide.offHelp")
            : servesNoSource(health)
              ? t("web.admin.tv.live.guide.scope.noneShort")
              : t("web.admin.tv.live.guide.onHelp")
        }
        actions={
          <>
            <label className="flex items-center gap-2 text-sm font-medium">
              <Switch
                aria-label={t("web.admin.tv.live.detail.enabled")}
                checked={source.enabled}
                disabled={busy || conflict || switching.pending}
                onCheckedChange={(enabled) => void setEnabled(enabled)}
              />
              {t(
                source.enabled
                  ? "web.admin.tv.channels.state.on"
                  : "web.admin.tv.channels.state.off",
              )}
            </label>
            <Button type="button" variant="outline" onClick={() => setConfirmDelete(true)}>
              <Trash2 className="size-4" aria-hidden="true" />
              {t("web.admin.tv.live.detail.delete")}
            </Button>
          </>
        }
      />

      <LiveOffNotice />
      {conflict ? (
        <EditorConflict onReload={reloadLatest} message={t("web.admin.tv.live.detail.conflict")} />
      ) : null}
      <ReloadNotice outcome={conflict ? null : reloaded} />
      <TvWriteError
        error={error}
        fieldErrors={fieldErrors}
        placed={[
          "name",
          "url",
          "file",
          "headers",
          "allow_private",
          ...Object.keys(fieldErrors).filter((key) => SCOPE_FIELD.test(key)),
        ]}
      />

      <RefreshPanel
        headingId={statusHeading}
        source={health}
        notice={
          servesNoSource(health)
            ? t("web.admin.tv.live.guide.scope.none")
            : lostListings(health) > 0
              ? t("web.admin.tv.live.guide.lost", counted(lostListings(health)))
              : undefined
        }
        facts={[
          t("web.admin.tv.live.sources.guideChannels", counted(health.channel_count)),
          t("web.admin.tv.live.sources.programs", counted(health.program_count)),
          ...(health.channels_gained
            ? [t("web.admin.tv.live.guide.gained", counted(health.channels_gained))]
            : []),
        ]}
        refresh={refresh}
        refreshing={refreshing}
        canRefresh={source.config_present}
        held={heldRefresh.panel}
        onRefresh={() => void startRefresh()}
      />
      {heldRefresh.dialog}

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
            what="guide"
            problem={problem}
            refusal={addressRefusal(t, fieldErrors, address.value, "guide")}
            inputId={addressId}
          />
          <GuideScopeField
            value={details.scope}
            onChange={(scope) => {
              setScopeError(false);
              clearFieldError(SCOPE_FIELD);
              setDetails({ ...details, scope });
            }}
            error={
              scopeError ? t("web.admin.tv.live.guide.scope.required") : scopeRefusal(fieldErrors)
            }
            inputId={scopeId}
          />
          <RefreshEveryField
            id={refreshId}
            value={details.refreshSeconds}
            onChange={(refreshSeconds) => setDetails({ ...details, refreshSeconds })}
            help={t("web.admin.tv.live.guide.refreshEveryHelp")}
          />
        </fieldset>
      </DetailCard>

      <GuideChannelsPanel source={health} headingId={channelsHeading} />

      <SaveBar
        placement="page"
        dirtyCount={changed.length}
        visible={dirty && !deleted}
        isSaving={busy}
        saveLabel={error ? t("common.tryAgain") : t("common.save")}
        canSave={!conflict}
        label={t("web.admin.tv.live.detail.saveLabel")}
        onSave={save}
        onDiscard={discard}
        message={
          conflict
            ? t("web.admin.tv.builder.save.afterReload")
            : t("web.admin.tv.builder.save.unsaved", { parts: joinList(changed) })
        }
      />

      <ConfirmDialog
        open={confirmDelete}
        onOpenChange={(open) => {
          if (deletion.running.current) return;
          setConfirmDelete(open);
          if (!open) setDeleteError(null);
        }}
        title={t("web.admin.tv.live.detail.deleteTitle", { name: source.name })}
        description={t("web.admin.tv.live.detail.deleteGuideDescription")}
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

/**
 * The channels the guide file names, a page at a time and by search: a guide
 * file can name thousands. A channel of a source is mapped to one of these on
 * the source's own page.
 */
function GuideChannelsPanel({
  source,
  headingId,
}: {
  source: AdminTvGuideSource;
  headingId: string;
}) {
  const t = useT();
  const [search, setSearch] = useState("");
  const query = useDebounce(search.trim(), 250);
  const searchId = useId();
  const found = useAdminTvGuideChannels(source.id, query, source.channel_count > 0);
  useRereadAfterRefresh(source.last_refresh_at, adminTvLiveKeys.guideChannels(source.id));
  const items = found.data?.pages.flatMap((page) => page.items) ?? [];

  return (
    <DetailCard
      title={t("web.admin.tv.live.guide.channelsTitle")}
      headingId={headingId}
      description={t("web.admin.tv.live.guide.channelsHelp")}
    >
      <div className="space-y-3 p-4 sm:p-5">
        {source.channel_count === 0 ? (
          <p className="text-muted-foreground text-sm">{t("web.admin.tv.live.guide.noChannels")}</p>
        ) : (
          <>
            <div className="max-w-md space-y-1.5">
              <Label htmlFor={searchId}>{t("web.admin.tv.live.mapping.search")}</Label>
              <Input
                id={searchId}
                type="search"
                autoComplete="off"
                value={search}
                onChange={(event) => setSearch(event.target.value)}
              />
            </div>
            <div aria-live="polite" className="space-y-2">
              {found.isError ? (
                <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
                  {t("web.admin.tv.live.mapping.searchFailed")}
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => void found.refetch()}
                  >
                    {t("common.retry")}
                  </Button>
                </div>
              ) : found.isLoading ? (
                <p className="text-muted-foreground text-sm">{t("common.loading")}</p>
              ) : items.length === 0 ? (
                <p className="text-muted-foreground text-sm">
                  {t("web.admin.tv.live.mapping.noneFound")}
                </p>
              ) : (
                <ul className="divide-border/60 grid divide-y text-sm md:grid-cols-2 md:gap-x-8">
                  {items.map((channel) => (
                    <li key={channel.key} className="min-w-0 py-2">
                      <span dir="auto" className="block truncate">
                        {channel.display_names.join(" · ") || channel.key}
                      </span>
                      <span dir="ltr" className="text-muted-foreground block truncate text-xs">
                        {channel.key}
                      </span>
                    </li>
                  ))}
                </ul>
              )}
              {found.hasNextPage ? (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={found.isFetchingNextPage}
                  onClick={() => void found.fetchNextPage()}
                >
                  {t("web.admin.tv.live.mapping.more")}
                </Button>
              ) : null}
            </div>
          </>
        )}
      </div>
    </DetailCard>
  );
}
