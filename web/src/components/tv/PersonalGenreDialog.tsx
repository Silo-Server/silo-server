import { useRef, useState, type ReactElement } from "react";
import { useQuery } from "@tanstack/react-query";

import type { ProfileRequestContextSnapshot } from "@/api/client";
import {
  allPersonalOptions,
  bulkPersonalChannels,
  type PersonalCreate,
} from "@/api/v2/personalChannelEditor";
import { readableErrorText } from "@/api/v2/request";
import { numberText, useT } from "@/i18n";
import { randomUUID } from "@/lib/uuid";
import { BulkGenrePicker } from "@/pages/admin-tv/BulkGenreDialog";
import { defaultTicks, genreRule, type BulkRow } from "@/pages/admin-tv/channelBulk";
import type { TvOrdering } from "@/pages/admin-tv/channelRule";
import { useSingleFlight } from "@/pages/admin-tv/useGuardedEditor";
import { keepSubmittedCreate } from "./personalChannelDraft";

export interface GenreDraft {
  ordering: TvOrdering;
  picked: ReadonlyMap<string, boolean>;
  ids: Map<string, string>;
}

export function PersonalGenreDialog({
  profile,
  maxBatch,
  paused,
  draft,
  onBack,
  onClose,
  onSaved,
}: {
  profile: ProfileRequestContextSnapshot;
  maxBatch: number;
  paused: ReactElement | null;
  draft: GenreDraft;
  onBack: (draft: GenreDraft) => void;
  onClose: () => void;
  onSaved: (id: string) => void;
}) {
  const t = useT();
  const ids = useRef(new Map(draft.ids));
  const [ordering, setOrdering] = useState(draft.ordering);
  const [picked, setPicked] = useState(draft.picked);
  const [error, setError] = useState("");
  // The first commit can consume the last place and change the next dry run.
  const [retry, setRetry] = useState<{ items: PersonalCreate[]; rows: BulkRow[] }>();
  const creation = useSingleFlight();
  const review = useQuery({
    queryKey: ["tv", profile.profileId, "personalGenres", maxBatch],
    enabled: !paused && !retry && maxBatch > 0,
    queryFn: async ({ signal }) => {
      if (maxBatch <= 0) throw new TypeError();
      const options = await allPersonalOptions(profile, { kind: "genre" }, signal);
      const genres = new Set(
        options.flatMap((item) => (typeof item.value === "string" ? [item.value] : [])),
      );
      const items: PersonalCreate[] = [...genres].map((name) => {
        const request_id = ids.current.get(name) ?? randomUUID();
        ids.current.set(name, request_id);
        return { request_id, name, schedule_rule: genreRule(name, ordering) };
      });
      // Review every genre, even beyond capacity. Only a single, atomic batch
      // can be saved. Match by request ID so a reordered answer stays correct.
      const rows: BulkRow[] = [];
      let limit = maxBatch;
      for (let from = 0; from < items.length; from += maxBatch) {
        const batch = items.slice(from, from + maxBatch);
        const data = await bulkPersonalChannels(profile, batch, true, signal);
        limit = Math.min(limit, data.remaining ?? maxBatch);
        const byId = new Map(data.items.map((item) => [item.request_id, item]));
        for (const item of batch) {
          const counts = byId.get(item.request_id);
          if (!counts) throw new TypeError();
          rows.push({
            genre: item.name,
            titles: counts.title_count,
            movies: counts.movie_count ?? 0,
            series: counts.series_count ?? 0,
            existing: counts.existing_channel_id
              ? { id: counts.existing_channel_id, name: item.name }
              : undefined,
          });
        }
      }
      return { items, rows, limit };
    },
    staleTime: Infinity,
    gcTime: 0,
    retry: false,
  });
  if (paused) return paused;
  const { rows, items } = retry ?? review.data ?? { rows: [], items: [] };
  const limit = review.data?.limit ?? 0;
  const ticked = defaultTicks(rows);
  for (const [name, on] of picked) {
    if (on) ticked.add(name);
    else ticked.delete(name);
  }
  // A choice kept across Back may have lost its last playable title.
  for (const row of rows) if (!row.titles) ticked.delete(row.genre);
  const chosen = retry?.items ?? items.filter((item) => ticked.has(item.name));
  const full = !retry && chosen.length > limit;
  const create = () =>
    creation.run(async () => {
      setError("");
      const batch =
        retry?.items ??
        chosen.map((item) => ({ ...item, schedule_rule: genreRule(item.name, ordering) }));
      try {
        const result = await bulkPersonalChannels(profile, batch, false);
        const saved = result.items[0]?.channel;
        if (!saved) throw new TypeError();
        onSaved(saved.id);
      } catch (err) {
        setRetry(keepSubmittedCreate(err, !!retry) ? { items: batch, rows } : undefined);
        setError(readableErrorText(err, t("web.tv.personal.saveFailed")));
      }
    });
  return (
    <BulkGenrePicker
      onClose={() => {
        if (!creation.running.current) onClose();
      }}
      onBack={() => onBack({ ids: ids.current, ordering, picked })}
      description={t("web.tv.personal.bulkDescription")}
      rows={rows}
      ordering={ordering}
      setOrdering={setOrdering}
      ticked={ticked}
      count={chosen.length}
      picked={picked}
      setPicked={(next) => {
        setError("");
        setPicked(next);
      }}
      ready={!!retry || review.isSuccess}
      loading={!retry && review.isPending}
      failed={!retry && review.isError}
      loadError={review.error}
      onRetry={() => void review.refetch()}
      blocked={full}
      error={full ? t("web.tv.personal.bulkLimit", { limit: numberText(limit) }) : error}
      pending={creation.pending}
      retryCreate={!!retry}
      onCreate={() => void create()}
    />
  );
}
