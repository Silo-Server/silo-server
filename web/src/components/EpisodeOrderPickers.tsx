// The episode order dialog's header controls: where the episodes come from
// (provider and order), which order the file names follow, and the season
// layout.
import { useState } from "react";
import { RadioGroup as RadioGroupPrimitive } from "radix-ui";
import { Check, ChevronDown } from "lucide-react";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { RadioDot } from "@/components/ui/radio-group";
import { Select, SelectContent, SelectItem, SelectTrigger } from "@/components/ui/select";
import type {
  EpisodeOrderFileFit,
  EpisodeOrderOption,
  EpisodeOrderState,
} from "@/hooks/queries/episodeOrder";
import { useT, type MessageKey, type Translate } from "@/i18n";
import {
  asProvider,
  chosenOrderLabel,
  fileOrderLabel,
  fitOf,
  ordersOf,
  otherProvider,
  providerLabel,
  PROVIDERS,
  titleMismatches,
  type FileFits,
  type FileOrder,
  type Provider,
} from "@/lib/seriesOrdering";
import { cn } from "@/lib/utils";

export type Source = "library" | Provider;
export type Layout = "seasons" | "absolute" | "custom";

export interface Draft {
  source: Source;
  /** An order of the source provider; empty is its default order. */
  orderId: string;
  /** The order the file names follow; "order" only with an order ID. */
  files: FileOrder;
  layout: Layout;
}

const KIND_KEY: Record<string, MessageKey> = {
  aired: "web.item.episodeOrder.kind.aired",
  dvd: "web.item.episodeOrder.kind.dvd",
  absolute: "web.item.episodeOrder.kind.absolute",
  digital: "web.item.episodeOrder.kind.digital",
  story_arc: "web.item.episodeOrder.kind.storyArc",
  production: "web.item.episodeOrder.kind.production",
  tv: "web.item.episodeOrder.kind.tv",
};

function orderMeta(t: Translate, order: EpisodeOrderOption) {
  const meta = [t(KIND_KEY[order.kind] ?? "web.item.episodeOrder.kind.alternate")];
  if (order.season_count > 0)
    meta.push(t("web.item.episodeOrder.order.seasons", { count: order.season_count }));
  if (order.episode_count > 0)
    meta.push(t("web.item.episodeOrder.order.episodes", { count: order.episode_count }));
  return meta.join(" · ");
}

/** A header control: a small caption over its value. */
const fieldClass =
  "border-border bg-surface hover:border-foreground/30 data-[state=open]:border-foreground/30 flex w-full flex-col items-start rounded-xl sm:w-auto sm:min-w-[15rem] border px-3 py-1.5 text-start";

function FieldCaption({ children }: { children: string }) {
  return (
    <span className="text-muted-foreground text-[0.625rem] font-medium tracking-wide uppercase">
      {children}
    </span>
  );
}

export function OrderPicker({
  state,
  draft,
  structure,
  fits,
  onChange,
}: {
  state: EpisodeOrderState;
  draft: Draft;
  structure: Provider;
  /** How the series' files fit the chosen order, once loaded. */
  fits: FileFits | undefined;
  onChange: (patch: Partial<Draft>) => void;
}) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const libraryProvider = asProvider(state.library_provider);
  const { entry, orders, selected } = ordersOf(state, draft, structure);
  const label = chosenOrderLabel(t, state, draft, structure);
  const fit = fitOf(fits, draft.files, structure);

  const sourceOption = (source: Source, title: string, body: string, disabled = false) => (
    <button
      key={source}
      type="button"
      role="radio"
      aria-checked={draft.source === source}
      disabled={disabled}
      onClick={() =>
        onChange(
          source === "library"
            ? { source, orderId: "" }
            : {
                source,
                orderId: "",
                // Files keep the naming they had unless it followed the
                // provider being replaced.
                files: draft.files === structure ? source : draft.files,
              },
        )
      }
      className={cn(
        "flex w-full flex-col rounded-lg border border-transparent px-3 py-2 text-start disabled:opacity-50",
        draft.source === source ? "bg-primary/10 border-primary/30" : "hover:bg-accent/50",
      )}
    >
      <span className="text-sm font-medium">{title}</span>
      <span className="text-muted-foreground text-xs leading-snug">{body}</span>
    </button>
  );

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger className={fieldClass}>
        <FieldCaption>{t("web.item.episodeOrder.title")}</FieldCaption>
        <span className="flex w-full min-w-0 items-center gap-2 text-sm font-semibold">
          <span className="truncate">
            {draft.source === "library"
              ? t("web.item.episodeOrder.summaryLibrary", { summary: label })
              : label}
          </span>
          {fits && fits.file_count > 0 && (
            <FitBadge matched={fits.matched_files} total={fits.file_count} fit={fit} />
          )}
          <ChevronDown
            className="text-muted-foreground ms-auto size-4 shrink-0"
            aria-hidden="true"
          />
        </span>
        {/* Kept while the fits load, so the header doesn't move when they arrive. */}
        <span className="text-muted-foreground min-h-4 text-[0.6875rem]">
          {fit && fit.titled_files > 0
            ? t("web.item.episodeOrder.files.titlesMatch", {
                matches: fit.title_matches,
                titled: fit.titled_files,
              })
            : null}
        </span>
      </PopoverTrigger>
      <PopoverContent
        collisionPadding={16}
        className="max-h-[min(var(--radix-popover-content-available-height),70dvh)] w-[min(40rem,calc(100vw-2rem))] overflow-y-auto p-2"
      >
        <div className="grid gap-2 sm:grid-cols-2">
          <div role="radiogroup" aria-label={t("web.item.episodeOrder.source.label")}>
            <p className="text-muted-foreground px-3 py-1.5 text-[0.6875rem] font-medium tracking-wide uppercase">
              {t("web.item.episodeOrder.source.label")}
            </p>
            {sourceOption(
              "library",
              t("web.item.episodeOrder.source.library", {
                provider: providerLabel(libraryProvider),
              }),
              t("web.item.episodeOrder.source.libraryBody", {
                provider: providerLabel(libraryProvider),
                other: providerLabel(otherProvider(libraryProvider)),
              }),
            )}
            {PROVIDERS.map((p) =>
              sourceOption(
                p,
                providerLabel(p),
                t(
                  p === "tvdb"
                    ? "web.item.episodeOrder.source.tvdbBody"
                    : "web.item.episodeOrder.source.tmdbBody",
                ),
                !state.providers.some((e) => e.provider === p),
              ),
            )}
          </div>
          <div role="radiogroup" aria-label={t("web.item.episodeOrder.order.label")}>
            <p className="text-muted-foreground px-3 py-1.5 text-[0.6875rem] font-medium tracking-wide uppercase">
              {t("web.item.episodeOrder.order.label")}
            </p>
            {orders.map((o) => {
              const on = o.id === selected?.id;
              return (
                <button
                  key={o.id}
                  type="button"
                  role="radio"
                  aria-checked={on}
                  disabled={draft.source === "library"}
                  onClick={() => {
                    onChange({ orderId: o.is_default ? "" : o.id });
                    setOpen(false);
                  }}
                  className={cn(
                    "flex w-full items-center gap-2 rounded-lg px-3 py-2 text-start disabled:opacity-60",
                    on ? "bg-accent" : "hover:bg-accent/50",
                  )}
                >
                  <span className="min-w-0 flex-1">
                    {/* The default order has one name everywhere: aired order. */}
                    <span className="block truncate text-sm font-medium">
                      {o.is_default ? t("web.item.episodeOrder.order.defaultName") : o.name}
                    </span>
                    <span className="text-muted-foreground block text-xs">{orderMeta(t, o)}</span>
                  </span>
                  {on && <Check className="text-primary size-4 shrink-0" aria-hidden="true" />}
                </button>
              );
            })}
            <p className="text-muted-foreground px-3 py-2 text-xs leading-relaxed">
              {entry?.failed
                ? t("web.item.episodeOrder.order.failed")
                : entry && !entry.supported
                  ? t("web.item.episodeOrder.order.unsupported")
                  : draft.source === "library"
                    ? t("web.item.episodeOrder.order.helpLibrary")
                    : t("web.item.episodeOrder.order.help")}
            </p>
          </div>
        </div>
      </PopoverContent>
    </Popover>
  );
}

/**
 * How many files an order places: green only when every file is placed and
 * every placed file's title agrees with its episode's.
 */
function FitBadge({
  matched,
  total,
  fit,
}: {
  matched: number;
  total: number;
  fit: EpisodeOrderFileFit | undefined;
}) {
  const t = useT();
  const all = matched === total;
  return (
    <span
      className={cn(
        "rounded-full px-1.5 py-px text-[0.6875rem] font-semibold whitespace-nowrap",
        all && titleMismatches(fit) === 0
          ? "bg-success/15 text-success-label"
          : "bg-warning/15 text-warning-label",
      )}
    >
      {all
        ? t("web.item.episodeOrder.files.fitsAll")
        : t("web.item.episodeOrder.files.fit", { matched, total })}
    </span>
  );
}

/** The file orders that can be chosen; "order" only when an order ID is chosen. */
function fileOrderOptions(draft: Draft): FileOrder[] {
  return draft.source !== "library" && draft.orderId !== "" ? [...PROVIDERS, "order"] : PROVIDERS;
}

export function FilesPicker({
  draft,
  structure,
  orderLabel,
  fits,
  onChange,
}: {
  draft: Draft;
  structure: Provider;
  /** The chosen order's name, which "order" files are named in. */
  orderLabel: string;
  fits: FileFits | undefined;
  onChange: (files: FileOrder) => void;
}) {
  const t = useT();
  const badge = (files: FileOrder) => {
    const fit = fitOf(fits, files, structure);
    return fits && fits.file_count > 0 && fit ? (
      <FitBadge matched={fit.matched_files} total={fits.file_count} fit={fit} />
    ) : null;
  };
  return (
    <Select value={draft.files} onValueChange={(v) => onChange(v as FileOrder)}>
      <SelectTrigger
        className={cn(fieldClass, "h-auto! flex-row items-center gap-2")}
        aria-label={t("web.item.episodeOrder.files.label")}
      >
        <span className="flex min-w-0 flex-1 flex-col items-start">
          <FieldCaption>{t("web.item.episodeOrder.files.label")}</FieldCaption>
          <span className="text-sm font-semibold">
            {fileOrderLabel(t, draft.files, orderLabel)}
          </span>
        </span>
      </SelectTrigger>
      <SelectContent position="popper" align="start" collisionPadding={16}>
        {fileOrderOptions(draft).map((files) => (
          <SelectItem key={files} value={files}>
            <span className="flex items-center gap-2">
              <span>{fileOrderLabel(t, files, orderLabel)}</span>
              {badge(files)}
            </span>
          </SelectItem>
        ))}
        <p className="text-muted-foreground max-w-80 px-2 py-1.5 text-xs leading-relaxed">
          {t("web.item.episodeOrder.files.help")}
        </p>
      </SelectContent>
    </Select>
  );
}

/**
 * The season layout: a vertical list of radios with their explanations on a
 * phone, a segmented pill above the chosen one's explanation from sm up.
 * The pill's segments share one width, so it keeps its size whichever is
 * chosen; arrow keys move between them (Radix radio group).
 */
export function LayoutSwitch({
  layout,
  structure,
  onChange,
  onCustomIntent,
}: {
  layout: Layout;
  structure: Provider;
  onChange: (layout: Layout) => void;
  /** The pointer or focus is on Custom: its arrangement can start loading. */
  onCustomIntent: () => void;
}) {
  const t = useT();
  const options: { value: Layout; label: string; body: string }[] = [
    {
      value: "seasons",
      label: t("web.item.episodeOrder.layout.seasons"),
      body: t("web.item.episodeOrder.layout.seasonsBody", { provider: providerLabel(structure) }),
    },
    {
      value: "absolute",
      label: t("web.item.episodeOrder.layout.absolute"),
      body: t("web.item.episodeOrder.layout.absoluteBody"),
    },
    {
      value: "custom",
      label: t("web.item.episodeOrder.layout.custom"),
      body: t("web.item.episodeOrder.layout.customBody"),
    },
  ];
  const current = options.find((o) => o.value === layout);
  return (
    <div className="flex w-full flex-col gap-1 sm:w-auto">
      <RadioGroupPrimitive.Root
        value={layout}
        onValueChange={(value) => onChange(value as Layout)}
        aria-label={t("web.item.episodeOrder.layout.label")}
        className="sm:border-border sm:bg-surface flex flex-col gap-1.5 sm:grid sm:grid-cols-3 sm:gap-0.5 sm:rounded-xl sm:border sm:p-1"
      >
        {options.map((o) => (
          <RadioGroupPrimitive.Item
            key={o.value}
            value={o.value}
            onPointerEnter={o.value === "custom" ? onCustomIntent : undefined}
            onFocus={o.value === "custom" ? onCustomIntent : undefined}
            className={cn(
              "group/radio focus-visible:ring-ring/50 outline-none focus-visible:ring-[3px]",
              // Phone: a card per layout, its explanation inside.
              "border-border data-[state=checked]:border-foreground/70 data-[state=checked]:bg-accent flex w-full items-start gap-2.5 rounded-xl border px-3 py-2.5 text-start",
              // sm up: one segment of the pill.
              "sm:data-[state=checked]:bg-foreground sm:data-[state=checked]:text-background sm:data-[state=unchecked]:text-muted-foreground sm:data-[state=unchecked]:hover:text-foreground sm:min-h-9 sm:items-center sm:justify-center sm:rounded-lg sm:border-0 sm:px-3 sm:py-0 sm:text-center sm:whitespace-nowrap",
            )}
          >
            <span className="mt-0.5 sm:hidden">
              <RadioDot />
            </span>
            <span className="flex min-w-0 flex-col">
              <span className="text-sm font-semibold">{o.label}</span>
              <span className="text-muted-foreground text-xs leading-snug sm:hidden">{o.body}</span>
            </span>
          </RadioGroupPrimitive.Item>
        ))}
      </RadioGroupPrimitive.Root>
      {current && (
        // Takes the pill's width without widening it.
        <p className="text-muted-foreground hidden w-0 min-w-full px-1 text-xs leading-snug sm:block">
          {current.body}
        </p>
      )}
    </div>
  );
}
