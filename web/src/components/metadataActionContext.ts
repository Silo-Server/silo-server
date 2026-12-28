import { createContext } from "react";

export type MetadataAction = "edit" | "match";

export interface MetadataActionRequest {
  action: MetadataAction;
  contentId: string;
  libraryId?: number;
}

/** Opens Edit Metadata or Match Item for a card; MetadataActionProvider shows it. */
export const MetadataActionContext = createContext<(request: MetadataActionRequest) => void>(
  () => undefined,
);
