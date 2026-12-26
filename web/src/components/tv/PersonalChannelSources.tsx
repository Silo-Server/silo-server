import { useId, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Check, Plus } from "lucide-react";

import type { ProfileRequestContextSnapshot } from "@/api/client";
import {
  allPersonalOptions,
  personalOptions,
  type PersonalOption,
} from "@/api/v2/personalChannelEditor";
import {
  CollectionOptionBody,
  CollectionSearchBar,
} from "@/components/homeRows/addRow/collectionChooser";
import type { CollectionFilter } from "@/components/homeRows/addRow/collectionSearch";
import { Button } from "@/components/ui/button";
import { FacetValuePicker } from "@/components/ui/facet-value-picker";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectTrigger,
  SelectValue,
  SelectContent,
  SelectItem,
} from "@/components/ui/select";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { collectionKindLabel } from "@/lib/collections/types";
import { TV_RULE_LIMITS, type RuleDraft } from "@/pages/admin-tv/channelRule";
import { ChannelSourcePicks } from "@/pages/admin-tv/ChannelSourcesField";
import {
  optionKey,
  pickedKey,
  useAllOptions,
  useSourceResults,
  type usePersonalSources,
} from "./usePersonalSources";
import { collectionKey, type ChannelSeed } from "./personalChannelDraft";

type Profile = ProfileRequestContextSnapshot;
function SourceResults({
  profile,
  query,
  filter,
  draft,
  onChange,
}: {
  profile: Profile;
  query: string;
  filter?: CollectionFilter;
  draft: RuleDraft;
  onChange: (draft: RuleDraft) => void;
}) {
  const t = useT();
  const list = useId();
  const client = useQueryClient();
  const q = useDebounce(query.trim(), 200);
  const series = filter === undefined;
  const results = useSourceResults(profile, series, q, q === query.trim());
  const items = (results.data?.pages.flatMap((page) => page.items) ?? []).filter(
    (item) => !filter || filter === "all" || filter === item.collection_type,
  );
  if (q !== query.trim() || results.isLoading)
    return (
      <p role="status" className="p-3 text-sm">
        {t("common.loading")}
      </p>
    );
  return (
    <>
      {items.map((item, index) => {
        if (!item.id) return null;
        const { id, kind } = item;
        const key = series ? id : collectionKey(id, kind === "personal_collection");
        const ids = series ? draft.seriesIds : draft.collectionIds;
        const added = ids.includes(key);
        const meta = [
          kind === "personal_collection" && t("web.home.addRow.collections.yours"),
          item.collection_type && collectionKindLabel(item.collection_type),
        ]
          .filter(Boolean)
          .join(" · ");
        return (
          <button
            key={key}
            type="button"
            className="hover:bg-accent focus-visible:bg-accent flex min-h-11 w-full items-center gap-3 rounded-xl px-3 py-2 text-start text-sm disabled:opacity-60"
            disabled={
              added || ids.length >= (series ? TV_RULE_LIMITS.series : TV_RULE_LIMITS.collections)
            }
            onClick={() => {
              client.setQueryData(pickedKey(profile, kind, id), item);
              onChange({ ...draft, [series ? "seriesIds" : "collectionIds"]: [...ids, key] });
            }}
          >
            {added ? (
              <Check aria-hidden className="size-4 shrink-0" />
            ) : (
              <Plus aria-hidden className="size-4 shrink-0" />
            )}
            {series ? (
              <bdi className="truncate">{item.label}</bdi>
            ) : (
              <CollectionOptionBody title={item.label} meta={meta} metaId={`${list}-${index}`} />
            )}
          </button>
        );
      })}
      {results.isError ? (
        <OptionRetry
          retry={() =>
            void (results.isFetchNextPageError ? results.fetchNextPage() : results.refetch())
          }
        />
      ) : results.hasNextPage ? (
        <Button
          type="button"
          variant="ghost"
          size="sm"
          disabled={results.isFetchingNextPage}
          onClick={() => void results.fetchNextPage()}
        >
          {t("web.tv.personal.moreOptions")}
        </Button>
      ) : !items.length ? (
        <p role="status" className="text-muted-foreground p-3 text-sm">
          {t("web.ui.select.noResults")}
        </p>
      ) : null}
    </>
  );
}

function OptionRetry({ retry }: { retry: () => void }) {
  const t = useT();
  return (
    <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
      {t("web.tv.personal.optionsFailed")}
      <Button type="button" variant="outline" size="sm" onClick={retry}>
        {t("common.retry")}
      </Button>
    </div>
  );
}

export function PersonalChannelSources({
  profile,
  draft,
  onChange,
  sources,
  inputId,
  start,
  collection,
}: {
  profile: Profile;
  draft: RuleDraft;
  onChange: (draft: RuleDraft) => void;
  sources: ReturnType<typeof usePersonalSources>;
  inputId: string;
  start?: string;
  collection?: ChannelSeed;
}) {
  const t = useT();
  const [query, setQuery] = useState("");
  const [filter, setFilter] = useState<CollectionFilter>(start === "list" ? "synced" : "all");
  const [open, setOpen] = useState(
    start === "series" || start === "collection" || start === "list",
  );
  const resultProps = { profile, draft, onChange, query };
  return (
    <div className="grid min-w-0 grid-cols-1 gap-3">
      <details open={open} onToggle={(event) => setOpen(event.currentTarget.open)}>
        <summary className="cursor-pointer text-sm font-medium">
          {joinList([t("web.tv.kind.series"), t("web.collections.page.title")])}
        </summary>
        {open && (
          <Tabs
            className="mt-3"
            defaultValue={start === "collection" || start === "list" ? "collections" : "series"}
            onValueChange={() => setQuery("")}
          >
            <TabsList className="max-w-full">
              <TabsTrigger value="series">{t("web.tv.kind.series")}</TabsTrigger>
              <TabsTrigger value="collections">{t("web.collections.page.title")}</TabsTrigger>
            </TabsList>
            <TabsContent value="series" className="grid grid-cols-1 gap-2">
              <Input
                id={inputId}
                type="search"
                value={query}
                aria-label={t("web.tv.kind.series")}
                placeholder={t("web.search.label")}
                maxLength={200}
                onChange={(e) => setQuery(e.target.value)}
              />
              <div className="border-border max-h-52 overflow-y-auto rounded-xl border p-1">
                <SourceResults {...resultProps} />
              </div>
            </TabsContent>
            <TabsContent
              value="collections"
              className="border-border overflow-hidden rounded-2xl border"
            >
              <CollectionSearchBar
                inputId={inputId}
                query={query}
                onQueryChange={setQuery}
                filter={filter}
                onFilterChange={setFilter}
              />
              <div className="max-h-64 overflow-y-auto p-1">
                <SourceResults {...resultProps} filter={filter} />
              </div>
            </TabsContent>
          </Tabs>
        )}
      </details>
      {sources.error ? <OptionRetry retry={sources.retry} /> : null}
      <ChannelSourcePicks
        draft={draft}
        onChange={onChange}
        seriesTitle={(_id, index) =>
          sources.series(index)?.label ?? t("web.tv.personal.sourceUnavailable")
        }
        collectionOf={(key) => {
          const selected = sources.collection(key);
          const seed =
            collection && collectionKey(collection.id, collection.personal) === key
              ? collection.title
              : undefined;
          return {
            name: selected?.label ?? seed ?? t("web.tv.personal.sourceUnavailable"),
            note: selected?.collection_type
              ? [
                  selected.kind === "personal_collection" && t("web.home.addRow.collections.yours"),
                  collectionKindLabel(selected.collection_type),
                ]
                  .filter(Boolean)
                  .join(" · ")
              : t("collections.collection"),
          };
        }}
        seasons={{
          key: profile.profileId,
          load: async (id, signal) =>
            (await allPersonalOptions(profile, { kind: "season", series_id: id }, signal)).flatMap(
              (item) => (typeof item.value === "number" ? [item.value] : []),
            ),
        }}
      />
    </div>
  );
}

export function DecadePicker({
  profile,
  value,
  onChange,
}: {
  profile: Profile;
  value: string;
  onChange: (value: number) => void;
}) {
  const t = useT();
  const decades = useAllOptions(profile, "decade");
  const choices = new Set((decades.data ?? []).map((item) => String(item.value)));
  if (value) choices.add(value);
  if (decades.isError) return <OptionRetry retry={() => void decades.refetch()} />;
  return (
    <Select value={value} onValueChange={(next) => onChange(Number(next))}>
      <SelectTrigger aria-label={t("web.catalog.rules.value")} className="h-9 min-w-40 flex-1">
        <SelectValue placeholder={t("web.catalog.rules.pickOne")} />
      </SelectTrigger>
      <SelectContent>
        {[...choices].map((item) => (
          <SelectItem key={item} value={item}>
            {t("web.collections.guidedRules.decadeOption", { decade: Number(item) })}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

export function RuleValue({
  profile,
  kind,
  value,
  onChange,
}: {
  profile: Profile;
  kind: PersonalOption["kind"];
  value: string;
  onChange: (value: string) => void;
}) {
  const t = useT();
  return (
    <FacetValuePicker
      key={kind}
      facet={{
        key: [...optionKey(profile, kind), "rule"],
        search: async (q, signal) => {
          const page = await personalOptions(
            profile,
            { kind, q: q || undefined, limit: 50 },
            signal,
          );
          return {
            values: page.items.flatMap((item) =>
              typeof item.value === "string" ? [{ value: item.value }] : [],
            ),
            hasMore: page.page?.has_more ?? false,
          };
        },
      }}
      value={value}
      onChange={onChange}
      placeholder={t("web.catalog.rules.pickValue")}
      searchLabel={t("web.catalog.rules.searchValues")}
      className="h-9 max-w-md min-w-40 flex-1"
    />
  );
}
