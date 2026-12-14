import { useState } from "react";
import { Layers } from "lucide-react";
import { useServerText } from "@/i18n";
import { useTitleRequestOptions } from "@/hooks/queries/useRequests";
import type { ActionBarSecondaryAction } from "./ActionBar";
import { SelectionDialog, type Title } from "./SelectionDialog";

// Only the server knows which copies are already in the library or in flight.
// Keep Play and the original request's state independent of this secondary action.
export function useRequestSelections(title: Title, enabled = true) {
  const text = useServerText();
  const settings = useTitleRequestOptions(
    title.media_type,
    title.tmdb_id,
    undefined,
    enabled,
    "selections",
  );
  const offer = settings.offer;
  const [opened, setOpened] = useState<string>();
  const key = title.media_type + "-" + title.tmdb_id;
  const label = offer?.versions?.length
    ? text("web.requests.selections.add", undefined, "Request another version")
    : text("web.requests.selections.view", undefined, "View requests");
  const action: ActionBarSecondaryAction | undefined =
    offer?.upgrade && (offer.selections?.length || offer.versions?.length)
      ? {
          id: "selections",
          label,
          icon: Layers,
          onClick: () => setOpened(key),
        }
      : undefined;
  return {
    action,
    dialogs:
      action && offer && opened === key ? (
        <SelectionDialog
          key={key}
          title={title}
          label={label}
          offer={offer}
          refreshing={settings.loading}
          refresh={settings.refresh}
          close={() => setOpened(undefined)}
        />
      ) : null,
  };
}
