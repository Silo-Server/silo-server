import { useId } from "react";
import { Check } from "lucide-react";
import { RadioGroup as RadioGroupPrimitive } from "radix-ui";
import { RadioDot, RadioGroup } from "@/components/ui/radio-group";
import type { CollectionOption } from "@/hooks/queries/useAllUserCollections";
import { useT } from "@/i18n";
import type { RowCollections } from "@/lib/homeRows/types";
import { CollectionOptionBody, CollectionSearchBar } from "./collectionChooser";
import { collectionEmptyText, collectionOptionMeta, useCollectionSearch } from "./collectionSearch";

/**
 * Step 2 of a collection row: search, a Manual / Smart / Synced list filter,
 * and one radio per collection with its poster, type and title count.
 * Collections already shown on this page are marked.
 */
export function CollectionPicker({
  collections,
  value,
  onPick,
  onPageIds,
  pageLabel,
}: {
  collections: RowCollections;
  /** The collection the row shows now, or "". */
  value: string;
  onPick: (option: CollectionOption) => void;
  /** Collections a row on this page already shows. */
  onPageIds: ReadonlySet<string>;
  pageLabel: string;
}) {
  const t = useT();
  const labelId = useId();
  const { options } = collections;
  const search = useCollectionSearch(options);
  const missing =
    value !== "" &&
    !collections.loading &&
    !collections.failed &&
    !options.some((option) => option.id === value);

  return (
    <div className="grid gap-2">
      <span id={labelId} className="text-sm font-medium">
        {t("web.home.addRow.collection.label")}
      </span>
      <div className="border-border @container overflow-hidden rounded-2xl border">
        <CollectionSearchBar
          count={options.length}
          query={search.query}
          onQueryChange={search.setQuery}
          filter={search.filter}
          onFilterChange={search.setFilter}
          libraries={search.libraries}
          library={search.library}
          onLibraryChange={search.setLibrary}
        />
        {missing ? (
          <p
            role="status"
            className="border-warning/40 bg-warning/10 border-b px-4 py-2.5 text-[0.8125rem]"
          >
            {t("web.home.addRow.collection.missing")}
          </p>
        ) : null}
        {search.shown.length > 0 ? (
          <RadioGroup
            aria-labelledby={labelId}
            value={value}
            onValueChange={(id) => {
              const picked = options.find((option) => option.id === id);
              if (picked) onPick(picked);
            }}
            className="max-h-[min(17.5rem,50dvh)] gap-0.5 overflow-y-auto p-[min(0.375rem,6px)] @[19rem]:p-1.5"
          >
            {search.shown.map((option) => (
              <CollectionRadio
                key={option.id}
                option={option}
                onPage={onPageIds.has(option.id)}
                pageLabel={pageLabel}
              />
            ))}
          </RadioGroup>
        ) : (
          <p role="status" className="text-muted-foreground px-4 py-6 text-sm">
            {collectionEmptyText(t, collections, search.query.trim(), search.library !== "all")}
          </p>
        )}
      </div>
    </div>
  );
}

function CollectionRadio({
  option,
  onPage,
  pageLabel,
}: {
  option: CollectionOption;
  onPage: boolean;
  pageLabel: string;
}) {
  const t = useT();
  const metaId = useId();
  const meta = collectionOptionMeta(option);
  return (
    <RadioGroupPrimitive.Item
      value={option.id}
      aria-label={option.title}
      aria-describedby={metaId}
      className="group/radio hover:bg-accent/60 focus-visible:ring-ring/50 data-[state=checked]:bg-accent grid grid-cols-[18px_minmax(0,1fr)] items-center gap-x-[min(0.75rem,10px)] gap-y-2 rounded-xl px-[min(0.75rem,10px)] py-2 text-start outline-none focus-visible:ring-[3px] disabled:cursor-not-allowed disabled:opacity-60 @[12rem]:grid-cols-[18px_2.25rem_minmax(0,1fr)] @[19rem]:grid-cols-[18px_2.25rem_minmax(0,1fr)_auto] @[19rem]:gap-3 @[19rem]:px-3"
    >
      <RadioDot />
      <CollectionOptionBody
        title={option.title}
        posterUrl={option.poster_url}
        thumbhash={option.poster_thumbhash}
        meta={meta}
        metaId={metaId}
        srMeta={
          onPage ? t("web.home.addRow.collection.metaOnPage", { meta, page: pageLabel }) : meta
        }
      />
      {onPage ? (
        <span
          aria-hidden
          // A minimum, not a fixed height, so it grows with Text Size (as in KindCard).
          className="bg-background/70 ring-border col-start-2 inline-flex min-h-[22px] max-w-full items-center gap-1 justify-self-start rounded-full px-2 py-0.5 text-xs font-semibold ring-1 ring-inset @[12rem]:col-start-3 @[19rem]:col-start-auto @[19rem]:justify-self-auto"
        >
          <Check className="text-success size-3 shrink-0" />
          <span className="min-w-0 break-words">
            {t("web.home.addRow.onPage", { page: pageLabel })}
          </span>
        </span>
      ) : null}
    </RadioGroupPrimitive.Item>
  );
}
