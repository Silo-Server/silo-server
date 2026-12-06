// What an item page mounts while Edit Metadata is open: the Metadata
// Manager's editor loads with the first Edit Metadata, not with the page.
import { Suspense, lazy } from "react";
import type { ItemMetadataDialogProps } from "./ItemMetadataDialog";

const ItemMetadataDialog = lazy(() => import("./ItemMetadataDialog"));

export function ItemMetadataDialogLoader(props: ItemMetadataDialogProps) {
  return (
    <Suspense fallback={null}>
      <ItemMetadataDialog {...props} />
    </Suspense>
  );
}
