// What an item page or a card's menu mounts while Edit Metadata is open: the
// Metadata Manager's editor loads with the first Edit Metadata, not with the
// page.
import { Suspense, type ReactNode } from "react";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { lazyWithExtraMessages, useAdminMessages, useT } from "@/i18n";
import type { ItemMetadataDialogProps } from "./ItemMetadataDialog";

const ItemMetadataDialog = lazyWithExtraMessages(() => import("./ItemMetadataDialog"));

interface ItemMetadataDialogLoaderProps extends ItemMetadataDialogProps {
  /** Shown while the editor's code and text load. Defaults to nothing. */
  loading?: ReactNode;
}

export function ItemMetadataDialogLoader({
  loading = null,
  ...props
}: ItemMetadataDialogLoaderProps) {
  return (
    <LocalErrorBoundary fallback={<LoadFailed onClose={props.onClose} />}>
      <MetadataEditor loading={loading} {...props} />
    </LocalErrorBoundary>
  );
}

function MetadataEditor({ loading, ...props }: ItemMetadataDialogLoaderProps) {
  // Throws when the admin text failed to load, as a failed chunk does.
  if (!useAdminMessages()) return loading;
  return (
    <Suspense fallback={loading}>
      <ItemMetadataDialog {...props} />
    </Suspense>
  );
}

/** The editor's code or text failed to download; only a reload brings it back. */
function LoadFailed({ onClose }: { onClose: () => void }) {
  const t = useT();
  return (
    <ConfirmDialog
      open
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
      title={t("web.shell.errorBoundary.title")}
      description={t("web.shell.errorBoundary.description")}
      confirmLabel={t("web.shell.errorBoundary.refresh")}
      cancelLabel={t("web.ui.close")}
      onConfirm={() => window.location.reload()}
    />
  );
}
