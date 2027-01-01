import { useEffect, useId, useState } from "react";
import { ArrowLeft, Plus, Trash2 } from "lucide-react";
import { Link, useNavigate, useParams } from "react-router";
import { toast } from "sonner";

import {
  adminTvScope,
  deleteAdminTvCollection,
  getAdminTvCollection,
  isTvEditConflict,
  replaceAdminTvCollectionContents,
  TV_CHANNEL_IDS_LIMIT,
  updateAdminTvCollection,
  type AdminTvCollection,
  type Guarded,
} from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { PageHeader } from "@/components/page/PageHeader";
import { SaveBar } from "@/components/SaveBar";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useLiveAccessSubjects } from "@/hooks/queries/admin/liveAccess";
import { useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useHasUnsavedChanges, useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT, type MessageKey } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { formatCount } from "@/lib/numberFormat";
import { DetailCard } from "@/pages/admin-users/detail/ui";

import { CollectionAddDialog } from "./CollectionAddDialog";
import {
  contentsBody,
  contentsOf,
  sameContents,
  useContentsDraft,
  withGroupReplaced,
  withLeftOut,
  withoutGroup,
} from "./collectionContents";
import type { CollectionContents } from "./collectionContents";
import { CollectionContentsPanel } from "./CollectionContentsPanel";
import { CollectionPreview } from "./CollectionPreview";
import { CollectionNews } from "./liveAccess/CollectionNews";
import { WhoHasAccess } from "./liveAccess/WhoHasAccess";
import {
  COLLECTION_ORDER_LABEL,
  COLLECTION_ORDERS,
  collectionDetailsOf,
  collectionPatch,
  type CollectionDetails,
  type CollectionOrder,
} from "./tvDrafts";
import { ReloadNotice, TvFieldError, TvWriteError, type ReloadOutcome } from "./tvPresentation";
import { focusHeading } from "./tvText";
import { GuideFilterField } from "./GuideFilterField";
import { LoadedRecord, type LoadedRecordText } from "./LoadedRecord";
import { rebase, useGuardedEditor, useSingleFlight } from "./useGuardedEditor";

const LIST = "/admin/live/collections";

const LOAD_TEXT: LoadedRecordText = {
  notFoundTitle: "web.admin.tv.collections.notFoundTitle",
  notFoundDescription: "web.admin.tv.collections.notFoundDescription",
  all: "web.admin.tv.collections.all",
  loadFailedTitle: "web.admin.tv.collections.loadFailedTitle",
  loading: "web.admin.tv.collections.loadingOne",
};

const DETAIL_LABEL: Record<keyof CollectionDetails, MessageKey> = {
  name: "web.admin.tv.collections.field.name",
  defaultVisible: "web.admin.tv.collections.filter.title",
  order: "web.admin.tv.collections.field.order",
};

export default function AdminTvCollectionDetail() {
  useAuth();
  const { id = "" } = useParams<{ id: string }>();
  return (
    <LoadedRecord
      key={`${adminTvScope()}:${id}`}
      read={(authority) => getAdminTvCollection(id, authority)}
      listHref={LIST}
      text={LOAD_TEXT}
    >
      {(loaded) => <CollectionEditor initial={loaded} />}
    </LoadedRecord>
  );
}

function CollectionEditor({ initial }: { initial: Guarded<AdminTvCollection> }) {
  const t = useT();
  const navigate = useNavigate();
  const invalidate = useInvalidateAdminTv();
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
    runSave,
    reload,
  } = useGuardedEditor(initial, (current) =>
    getAdminTvCollection(current.value.id, current.profileContext),
  );
  const collection = editor.value;
  useDocumentTitle(collection.name);
  // The lineup is never read here: the list below reads the rows of the
  // page it shows, and the picker a page of what the server finds.
  // The ids of the list that name no channel any more, as the pages shown found them.
  const [gone, setGone] = useState<ReadonlySet<string>>(new Set());

  // The admin's inputs; a reload after a conflict keeps what was changed here.
  const [details, setDetails] = useState(() => collectionDetailsOf(collection));
  const {
    contents,
    overflow,
    draft,
    replace: replaceContents,
    edit: editContents,
  } = useContentsDraft(contentsOf(collection));
  // The admin's own contents, set aside by a reload that showed someone else's.
  const [shelved, setShelved] = useState<CollectionContents | null>(null);
  const [adding, setAdding] = useState(false);
  const [reloaded, setReloaded] = useState<ReloadOutcome | null>(null);
  const [nameError, setNameError] = useState("");
  const holders = useLiveAccessSubjects({ collectionId: collection.id, access: "has" }, true);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [deleted, setDeleted] = useState(false);
  const deletion = useSingleFlight();

  const detailsDirty = Object.keys(collectionPatch(details, collection)).length > 0;
  // What its groups hold is the sources', which a refresh can change under
  // the page: only which groups it keeps, and what it leaves out, is edited.
  const contentsDirty = !sameContents(contents, contentsOf(collection));
  // Listed channels that no longer exist; the server refuses a list naming one.
  const missing = contents.channelIds.filter((id) => gone.has(id));
  // A deleted collection has nothing left to lose: its edits stop counting,
  // and the page leaves once the guard has seen that, so it does not ask.
  const dirty = detailsDirty || contentsDirty;
  if (saveFailed && !dirty) clearError();
  useReportUnsavedChanges((dirty || shelved !== null) && !deleted, busy);
  const guarded = useHasUnsavedChanges();
  useEffect(() => {
    if (deleted && !guarded) navigate(LIST, { replace: true });
  }, [deleted, guarded, navigate]);

  const nameId = useId();
  const nameErrorId = useId();
  const nameRefusalId = useId();
  const orderId = useId();
  const orderRefusalId = useId();
  const detailsHeadingId = useId();
  const contentsHeadingId = useId();

  /**
   * After a conflict: the details field by field. What it holds is one
   * value, so two edits to it are not merged: when both sides changed
   * it, theirs is shown and the admin's is set aside to put back on purpose.
   */
  async function reloadLatest() {
    const moved = await reload();
    if (!moved) return;
    const { previous, latest } = moved;
    const detailsNow = rebase(details, collectionDetailsOf(previous), collectionDetailsOf(latest));
    setDetails(detailsNow.next);
    const named = (keys: (keyof CollectionDetails)[]) => keys.map((key) => t(DETAIL_LABEL[key]));
    const outcome: ReloadOutcome = {
      updated: named(detailsNow.updated),
      kept: named(detailsNow.kept),
      overwrites: named(detailsNow.overwrites),
    };
    const listLabel = t("web.admin.tv.collections.contents.title");
    const [before, now] = [contentsOf(previous), contentsOf(latest)];
    const mine = !sameContents(contents, before);
    const theirs = !sameContents(before, now);
    if (!mine) {
      replaceContents(now);
      if (theirs) outcome.updated.push(listLabel);
    } else if (!theirs) {
      outcome.kept.push(listLabel);
    } else if (!sameContents(contents, now)) {
      setShelved(contents);
      replaceContents(now);
    }
    setReloaded(outcome);
    // The other admin may have deleted a channel this list still names:
    // the rows it shows are read again. What is known to be deleted stays
    // known; a deleted channel's id is never another channel's.
    void invalidate();
  }

  /**
   * One save: the details, then what it holds under the validator that write
   * answered. What landed stays saved when a later write is refused.
   */
  async function save() {
    if (!details.name.trim()) {
      setNameError(t("web.admin.tv.collections.nameRequired"));
      document.getElementById(nameId)?.focus();
      return;
    }
    const saved = await runSave(async (start) => {
      let current = start;
      try {
        if (detailsDirty) {
          current = await updateAdminTvCollection(current, collectionPatch(details, current.value));
          setDetails(collectionDetailsOf(current.value));
        }
        if (contentsDirty) {
          current = await replaceAdminTvCollectionContents(current, contentsBody(contents));
          replaceContents(contentsOf(current.value));
          setShelved(null);
        }
        return current;
      } catch (err) {
        // The writes before the refused one are saved: their validator is the page's.
        if (current !== start) adopt(current);
        throw err;
      }
    });
    // Either way the lists are read again: a refused channel list may name a
    // channel deleted since this page listed it, and its row is then marked.
    void invalidate();
    if (saved) {
      setReloaded(null);
      toast.success(t("web.admin.tv.collections.saved"));
      focusHeading(detailsHeadingId);
    }
  }

  function discard() {
    setNameError("");
    clearError();
    setDetails(collectionDetailsOf(collection));
    replaceContents(contentsOf(collection));
    setShelved(null);
    focusHeading(detailsHeadingId);
  }

  const remove = () =>
    deletion.run(async () => {
      setDeleteError(null);
      try {
        await deleteAdminTvCollection(editor);
        void invalidate();
        toast.success(t("web.admin.tv.collections.deleted", { name: collection.name }));
        setDeleted(true);
      } catch (err) {
        if (isTvEditConflict(err)) {
          // Stale like any other write: the page's conflict notice offers the
          // reload, after which Delete carries the current validator.
          setConfirmDelete(false);
          markConflict();
        } else setDeleteError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      }
    });

  const changedParts = [
    ...(detailsDirty ? [t("web.admin.tv.collections.details")] : []),
    ...(contentsDirty ? [t("web.admin.tv.collections.contents.part")] : []),
  ];
  // What joins later waits for them.
  const limitedProfiles = (holders.data?.pages ?? [])
    .flatMap((page) => page.items)
    .filter(({ kind }) => kind === "profile").length;
  const manual = details.order === "manual";

  return (
    <div className={cn("space-y-6 pb-4 sm:pb-6", TOUCH_TARGETS)}>
      <UnsavedChangesGuard />
      <Button asChild variant="ghost" size="sm" className="-ms-2">
        <Link to={LIST}>
          <ArrowLeft className="size-4 rtl:rotate-180" aria-hidden="true" />
          {t("web.admin.tv.collections.all")}
        </Link>
      </Button>
      <PageHeader
        title={<span dir="auto">{collection.name}</span>}
        actions={
          <Button
            type="button"
            variant="outline"
            disabled={busy}
            onClick={() => setConfirmDelete(true)}
          >
            <Trash2 className="size-4" aria-hidden="true" />
            {t("web.admin.tv.collections.delete")}
          </Button>
        }
      />

      {conflict ? (
        <EditorConflict onReload={reloadLatest} message={t("web.admin.tv.conflict.collection")} />
      ) : null}
      <ReloadNotice outcome={conflict ? null : reloaded} />
      <TvWriteError error={error} fieldErrors={fieldErrors} placed={["name", "channel_order"]} />

      <DetailCard
        title={t("web.admin.tv.collections.detailsTitle")}
        headingId={detailsHeadingId}
        className="[&_h3]:text-base"
      >
        <div className="space-y-4 p-4 sm:p-5">
          {/* Off while a save runs: its answer replaces the inputs, and must not
              take an edit made meanwhile with it. */}
          <fieldset
            disabled={busy}
            className="grid min-w-0 gap-4 sm:grid-cols-[minmax(0,28rem)_auto] sm:justify-start"
          >
            <div className="min-w-0 space-y-1.5">
              <Label htmlFor={nameId}>{t("web.admin.tv.collections.field.name")}</Label>
              <Input
                id={nameId}
                value={details.name}
                maxLength={200}
                required
                aria-invalid={nameError || fieldErrors.name ? true : undefined}
                aria-describedby={
                  nameError ? nameErrorId : fieldErrors.name ? nameRefusalId : undefined
                }
                onChange={(event) => {
                  setNameError("");
                  clearFieldError("name");
                  setDetails({ ...details, name: event.target.value });
                }}
              />
              {nameError ? (
                <p id={nameErrorId} className="text-destructive text-xs">
                  {nameError}
                </p>
              ) : (
                <TvFieldError id={nameRefusalId}>{fieldErrors.name}</TvFieldError>
              )}
            </div>
            <div className="min-w-0 space-y-1.5">
              <Label htmlFor={orderId}>{t("web.admin.tv.collections.field.order")}</Label>
              <Select
                value={details.order}
                onValueChange={(order) => {
                  clearFieldError("channel_order");
                  setDetails({ ...details, order: order as CollectionOrder });
                }}
              >
                <SelectTrigger
                  id={orderId}
                  className="w-64 max-w-full"
                  aria-invalid={fieldErrors.channel_order ? true : undefined}
                  aria-describedby={fieldErrors.channel_order ? orderRefusalId : undefined}
                >
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {COLLECTION_ORDERS.map((order) => (
                    <SelectItem key={order} value={order}>
                      {/* Its groups' channels have no order of their own to keep. */}
                      {order === "manual" && contents.groups.length > 0
                        ? t("web.admin.tv.collections.order.yoursFirst")
                        : t(COLLECTION_ORDER_LABEL[order])}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <TvFieldError id={orderRefusalId}>{fieldErrors.channel_order}</TvFieldError>
            </div>
          </fieldset>
          <GuideFilterField
            defaultVisible={details.defaultVisible}
            onChange={(defaultVisible) => setDetails({ ...details, defaultVisible })}
            disabled={busy}
          />
        </div>
      </DetailCard>

      <CollectionNews
        collection={collection}
        contents={contents}
        edited={contentsDirty}
        disabled={busy}
        onLeaveOut={(id) => editContents((now) => withLeftOut(now, id, undefined, true))}
        onReplaceGroup={(gone, next) =>
          editContents((now) =>
            next
              ? withGroupReplaced(now, gone, {
                  source_id: gone.source_id,
                  group: next.group,
                  channel_count: next.channels,
                  left_out_count: 0,
                  state: "following",
                })
              : withoutGroup(now, gone, [], false),
          )
        }
      />
      <CollectionPreview
        collection={collection}
        contents={contents}
        order={details.order}
        edited={contentsDirty}
      />

      <DetailCard
        title={t("web.admin.tv.collections.contents.title")}
        headingId={contentsHeadingId}
        className="[&>div:first-child]:items-center [&>div:first-child_h3]:text-base"
        actions={
          contents.channelIds.length > 0 || contents.groups.length > 0 ? (
            <Button type="button" size="sm" disabled={busy} onClick={() => setAdding(true)}>
              <Plus aria-hidden="true" />
              {t("web.admin.tv.collections.contents.add")}
            </Button>
          ) : null
        }
      >
        <div className="space-y-5 p-4 sm:p-5">
          {shelved ? (
            <div role="status" className="surface-panel-subtle space-y-2 rounded-xl p-3 text-sm">
              <p>{t("web.admin.tv.collections.channels.shelved.message")}</p>
              <div className="flex flex-wrap gap-2">
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    replaceContents(shelved);
                    setShelved(null);
                    focusHeading(contentsHeadingId);
                  }}
                >
                  {t("web.admin.tv.collections.channels.shelved.use")}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  onClick={() => {
                    setShelved(null);
                    focusHeading(contentsHeadingId);
                  }}
                >
                  {t("web.admin.tv.collections.channels.shelved.discard")}
                </Button>
              </div>
            </div>
          ) : null}
          {missing.length > 0 ? (
            <div role="alert" className="space-y-2 text-sm">
              <p>
                {t("web.admin.tv.collections.channels.missingNotice", {
                  count: missing.length,
                  count_text: formatCount(missing.length),
                })}
              </p>
              <Button
                type="button"
                size="sm"
                variant="outline"
                onClick={() => {
                  editContents((now) => ({
                    ...now,
                    channelIds: now.channelIds.filter((id) => !missing.includes(id)),
                  }));
                  focusHeading(contentsHeadingId);
                }}
              >
                {t("web.admin.tv.collections.channels.removeMissing")}
              </Button>
            </div>
          ) : null}
          {overflow && !adding ? (
            <p role="alert" className="text-destructive text-sm">
              {t("web.admin.tv.collections.channelLimit", {
                limit: formatCount(TV_CHANNEL_IDS_LIMIT),
              })}
            </p>
          ) : null}
          <CollectionContentsPanel
            contents={contents}
            draft={draft}
            manual={manual}
            disabled={busy}
            headingId={contentsHeadingId}
            onEdit={editContents}
            onAdd={() => setAdding(true)}
            onMissing={(ids) => setGone((known) => new Set([...known, ...ids]))}
          />
        </div>
      </DetailCard>

      <WhoHasAccess
        asked={{ collectionId: collection.id }}
        help={t("web.admin.tv.liveAccess.who.help", {
          link: (chunks) => (
            <Link className="text-foreground underline underline-offset-2" to={LIST}>
              {chunks}
            </Link>
          ),
        })}
      />

      <CollectionAddDialog
        open={adding}
        onOpenChange={setAdding}
        name={collection.name}
        contents={contents}
        overflow={overflow}
        limitedProfiles={limitedProfiles}
        disabled={busy}
        onEdit={editContents}
        onClosed={() => focusHeading(contentsHeadingId)}
      />

      <SaveBar
        placement="page"
        dirtyCount={changedParts.length}
        visible={dirty && !deleted}
        isSaving={busy}
        saveLabel={error ? t("common.tryAgain") : t("common.save")}
        canSave={!conflict && missing.length === 0}
        label={t("web.admin.tv.builder.collection.saveLabel")}
        onSave={save}
        onDiscard={discard}
        message={
          conflict
            ? t("web.admin.tv.builder.save.afterReload")
            : missing.length > 0
              ? t("web.admin.tv.builder.collection.saveBlocked")
              : t("web.admin.tv.builder.save.unsaved", { parts: joinList(changedParts) })
        }
      />

      <ConfirmDialog
        open={confirmDelete}
        onOpenChange={(open) => {
          // Confirming keeps the dialog open while the delete runs, so a
          // refusal is said here and a second press finds the button off.
          if (deletion.running.current) return;
          setConfirmDelete(open);
          if (!open) setDeleteError(null);
        }}
        title={t("web.admin.tv.collections.deleteTitle", { name: collection.name })}
        description={t("web.admin.tv.liveAccess.collection.deleteText")}
        confirmLabel={t("web.admin.tv.collections.delete")}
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
