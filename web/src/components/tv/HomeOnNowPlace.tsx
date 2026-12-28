import { Suspense, useCallback, useState } from "react";

import type { TVHomeRow } from "@/api/v2/tvHomeRows";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { useTVProfileId } from "@/hooks/queries/tv";
import { lazyWithExtraMessages, useT } from "@/i18n";
import { onNowSourceOf } from "@/lib/homeRows/onNowSource";
import { homeOnNowHint, type OnNowPlace } from "@/utils/storage";

import { HomeOnNowFrame } from "./HomeOnNowFrame";

// Home is part of the launch bundle. The row's code is not: only a profile
// with an On Now row downloads it.
const HomeOnNowRow = lazyWithExtraMessages(() =>
  import("./HomeOnNowRow").then((module) => ({ default: module.HomeOnNowRow })),
);

/**
 * An On Now row in its place among Home's sections, as the server describes
 * it, or only its place while the server has not said.
 */
export function HomeOnNowPlace({ row }: { row: TVHomeRow | OnNowPlace }) {
  return "source" in row ? <DescribedRow row={row} /> : <HomeOnNowFrame />;
}

function DescribedRow({ row }: { row: TVHomeRow }) {
  const t = useT();
  const profileId = useTVProfileId();
  const { id, after } = row;
  // The frame is drawn where cards stood last time. A row with none yet, or
  // with none ever, takes no room until it has some.
  const [held] = useState(() => homeOnNowHint.get(profileId).some((place) => place.id === id));
  const onRead = useCallback(
    (hasCards: boolean) => homeOnNowHint.note(profileId, { id, after }, hasCards),
    [after, id, profileId],
  );
  const title = row.title || t("web.home.rows.kinds.tvOnNow");
  return (
    <LocalErrorBoundary>
      <Suspense fallback={held ? <HomeOnNowFrame title={title} /> : null}>
        <HomeOnNowRow
          title={title}
          source={onNowSourceOf(row)}
          limit={row.item_limit}
          held={held}
          onRead={onRead}
        />
      </Suspense>
    </LocalErrorBoundary>
  );
}
