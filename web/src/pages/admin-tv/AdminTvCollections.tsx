import { useRef, useState, type FormEvent } from "react";
import { ListVideo, Plus } from "lucide-react";
import { useNavigate } from "react-router";

import { adminTvScope, type AdminTvCollection } from "@/api/v2/adminTv";
import { PageHeader } from "@/components/page/PageHeader";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { useLiveAccessActive } from "@/hooks/queries/admin/liveAccess";
import { useAdminTvCollections, useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { CollectionChoices, SetupDialog } from "./SetupChoices";
import { SourcePicker, SourceGroupPicker } from "./access/accessPickers";
import type { PickerOption } from "./access/pickerPage";
import { GroupCollectionDialog } from "./live/GroupCollectionDialog";
import { NewCollectionFields } from "./NewCollectionFields";
import { CollectionList } from "./CollectionList";
import { useSingleFlight } from "./useGuardedEditor";
import { useNewCollection } from "./useNewCollection";

export default function AdminTvCollections() {
  useAuth();
  return <CollectionsPage key={adminTvScope()} />;
}

function CollectionsPage() {
  const t = useT();
  useDocumentTitle(t("web.admin.tv.nav.collections"));
  const navigate = useNavigate();
  const collections = useAdminTvCollections();
  const active = useLiveAccessActive();
  const invalidate = useInvalidateAdminTv();
  const [creating, setCreating] = useState<"choose" | "manual" | "group" | null>(null);
  const close = () => {
    setCreating(null);
    requestAnimationFrame(() => newButton.current?.focus());
  };
  const created = (collection: AdminTvCollection) => {
    void invalidate();
    navigate(`/admin/live/collections/${encodeURIComponent(collection.id)}`);
  };
  const newButton = useRef<HTMLButtonElement>(null);

  return (
    <div className={cn("space-y-6 pb-4 sm:pb-6", TOUCH_TARGETS)}>
      <PageHeader
        title={t("web.admin.tv.nav.collections")}
        subtitle={t(
          active
            ? "web.admin.tv.liveAccess.collections.subtitle"
            : "web.admin.tv.collections.subtitle",
        )}
        actions={
          <Button ref={newButton} type="button" onClick={() => setCreating("choose")}>
            <Plus className="size-4" aria-hidden="true" />
            {t("web.admin.tv.collections.new")}
          </Button>
        }
      />

      {collections.isError ? (
        <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
          {t("web.admin.tv.collections.loadFailed")}
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void collections.refetch()}
          >
            {t("common.retry")}
          </Button>
        </div>
      ) : collections.isLoading ? (
        <p role="status" className="text-muted-foreground text-sm">
          {t("web.admin.tv.collections.loading")}
        </p>
      ) : (collections.data ?? []).length === 0 ? (
        <div className="surface-panel-subtle rounded-2xl p-8 text-center">
          <ListVideo className="text-muted-foreground mx-auto size-8" aria-hidden="true" />
          <h2 className="mt-3 text-lg font-semibold">
            {t("web.admin.tv.collections.empty.title")}
          </h2>
          <p className="text-muted-foreground mx-auto mt-1 max-w-md text-sm">
            {t("web.admin.tv.collections.empty.body")}
          </p>
        </div>
      ) : (
        <CollectionList collections={collections.data ?? []} />
      )}

      {creating === "choose" && (
        <SetupDialog title={t("web.admin.tv.collections.new")} onClose={close}>
          <CollectionChoices
            onManual={() => setCreating("manual")}
            onGroup={() => setCreating("group")}
          />
        </SetupDialog>
      )}
      {creating === "manual" && <CreateCollectionDialog onClose={close} onCreated={created} />}
      {creating === "group" && <GroupPicker onClose={close} onCreated={created} />}
    </div>
  );
}

function CreateCollectionDialog({
  onClose,
  onCreated,
}: {
  onClose: () => void;
  onCreated: (collection: AdminTvCollection) => void;
}) {
  const t = useT();
  const draft = useNewCollection();
  const creation = useSingleFlight();

  function submit(event: FormEvent) {
    event.preventDefault();
    void creation.run(async () => {
      const collection = await draft.create();
      if (collection) onCreated(collection);
    });
  }

  return (
    <Dialog
      open
      onOpenChange={(open) => (open || creation.running.current ? undefined : onClose())}
    >
      <DialogContent className={cn("sm:max-w-md", TOUCH_TARGETS)}>
        <DialogHeader>
          <DialogTitle>{t("web.admin.tv.collections.create.title")}</DialogTitle>
          <DialogDescription>{t("web.admin.tv.collections.create.description")}</DialogDescription>
        </DialogHeader>
        <form className="space-y-4" onSubmit={submit} noValidate>
          <NewCollectionFields draft={draft} />
          <DialogFooter>
            <Button type="button" variant="outline" disabled={creation.pending} onClick={onClose}>
              {t("common.cancel")}
            </Button>
            <Button type="submit" disabled={creation.pending}>
              {creation.pending ? t("web.ui.saving") : t("web.admin.tv.collections.create.submit")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function GroupPicker({
  onClose,
  onCreated,
}: {
  onClose: () => void;
  onCreated: (collection: AdminTvCollection) => void;
}) {
  const t = useT();
  const [source, setSource] = useState<PickerOption | null>(null);
  const [group, setGroup] = useState<PickerOption | null>(null);
  const [ready, setReady] = useState(false);
  if (ready && source && group)
    return (
      <GroupCollectionDialog
        sourceId={source.id}
        group={group.id}
        onClose={onClose}
        onMade={onCreated}
      />
    );
  return (
    <SetupDialog title={t("web.admin.tv.setup.fromGroupTitle")} onClose={onClose}>
      <SourcePicker
        value={source}
        onChange={(next) => {
          setSource(next);
          setGroup(null);
        }}
      />
      {source && (
        <SourceGroupPicker key={source.id} sourceId={source.id} value={group} onChange={setGroup} />
      )}
      <Button disabled={!group} onClick={() => setReady(true)}>
        {t("web.admin.tv.setup.fromGroup")}
      </Button>
    </SetupDialog>
  );
}
