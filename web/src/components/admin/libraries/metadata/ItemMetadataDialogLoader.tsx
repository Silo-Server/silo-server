// What an item page mounts while Edit Metadata is open: the Metadata
// Manager's editor loads with the first Edit Metadata, not with the page.
import { Suspense, lazy } from "react";
import { ensureExtraMessages, useAdminMessages } from "@/i18n";
import type { ItemMetadataDialogProps } from "./ItemMetadataDialog";

const ItemMetadataDialog = lazy(() =>
  Promise.all([import("./ItemMetadataDialog"), ensureExtraMessages()]).then(([module]) => module),
);

export function ItemMetadataDialogLoader(props: ItemMetadataDialogProps) {
  if (!useAdminMessages({ optional: true })) return null;
  return (
    <Suspense fallback={null}>
      <ItemMetadataDialog {...props} />
    </Suspense>
  );
}
