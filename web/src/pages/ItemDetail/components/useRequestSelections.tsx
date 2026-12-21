import { useState } from "react";
import { Layers } from "lucide-react";
import { useT } from "@/i18n";
import { useTitleRequestOptions } from "@/hooks/queries/useRequests";
import { requestChoices } from "@/lib/requestOptions";
import type { ActionBarSecondaryAction } from "./ActionBar";
import { SelectionDialog, type Title } from "./SelectionDialog";

// Only the server knows which copies are already in the library or in flight.
// Keep Play and the original request's state independent of this secondary action.
export function useRequestSelections(title: Title, enabled = true) {
  const t = useT();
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
  const hasChoices = requestChoices(offer).length > 0;
  const label = hasChoices ? t("web.requests.selections.add") : t("web.requests.selections.view");
  const action: ActionBarSecondaryAction | undefined =
    offer?.upgrade && (offer.selections?.length || hasChoices)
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
