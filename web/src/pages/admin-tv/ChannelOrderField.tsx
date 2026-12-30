import { useId, useState, type ReactNode } from "react";
import { Shuffle } from "lucide-react";

import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { RadioCardItem, RadioGroup } from "@/components/ui/radio-group";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { numberText, useT, type MessageKey } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";

import {
  MAX_EPISODES_PER_TURN,
  randomSeed,
  type RuleDraft,
  type TvBalance,
  type TvOrdering,
  type TvShowStart,
} from "./channelRule";
import { TvFieldError } from "./tvPresentation";

/** The choices offered: the two date orders are one, with a direction under it. */
type Choice = "shuffle_shows" | "shuffle" | "date" | "added" | "collection_order";
const CHOICE_TEXT: Record<Choice, { name: MessageKey; help: MessageKey }> = {
  shuffle_shows: {
    name: "web.admin.tv.builder.how.shows",
    help: "web.admin.tv.builder.how.showsHelp",
  },
  shuffle: {
    name: "web.admin.tv.builder.order.shuffle",
    help: "web.admin.tv.builder.how.everythingHelp",
  },
  date: { name: "web.admin.tv.builder.how.date", help: "web.admin.tv.builder.how.dateHelp" },
  added: {
    name: "web.admin.tv.builder.order.added",
    help: "web.admin.tv.builder.how.addedHelp",
  },
  collection_order: {
    name: "web.admin.tv.builder.order.collectionOrder",
    help: "web.admin.tv.builder.how.collectionHelp",
  },
};

const isDate = (ordering: TvOrdering) => ordering === "oldest_first" || ordering === "newest_first";

/** One small choice of an order: its label over a menu, and a line on what it does. */
function OptionSelect<T extends string>({
  label,
  value,
  options,
  help,
  onChange,
}: {
  label: string;
  value: T;
  options: readonly { value: T; label: string }[];
  help?: string;
  onChange: (value: T) => void;
}) {
  const id = useId();
  return (
    <div className="min-w-0 space-y-1.5">
      <Label htmlFor={id}>{label}</Label>
      <Select value={value} onValueChange={(next) => onChange(next as T)}>
        <SelectTrigger
          id={id}
          className="w-full max-w-72"
          aria-describedby={help ? `${id}-help` : undefined}
        >
          <SelectValue />
        </SelectTrigger>
        <SelectContent className={TOUCH_TARGETS}>
          {options.map((option) => (
            <SelectItem key={option.value} value={option.value}>
              {option.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {help ? (
        <p id={`${id}-help`} className="text-muted-foreground max-w-72 text-xs">
          {help}
        </p>
      ) : null}
    </div>
  );
}

/**
 * How a channel plays what it holds: each way named for what the viewer
 * gets, one under the other, with the chosen one's own settings directly
 * under it. The collection's own order is offered while the rule's one
 * source is a manual or list-synced collection; chosen and no longer
 * possible, it stays and says why, and the page does not save it.
 */
export function ChannelOrderField({
  draft,
  onChange,
  collectionOrder,
  airedShows = [],
  moviesOnly = false,
  oneFixedOrder = false,
  refusals = {},
}: {
  draft: RuleDraft;
  onChange: (next: RuleDraft) => void;
  /** Whether the rule's sources allow the collection's own order; undefined while they are not known. */
  collectionOrder: boolean | undefined;
  /** The shows the saved channel plays: those have a place already, wherever a show would start. */
  airedShows?: readonly string[];
  /** With movies alone there are no shows to take turns. */
  moviesOnly?: boolean;
  /** The stored rule repeats one shuffle, and nothing here was changed yet. */
  oneFixedOrder?: boolean;
  refusals?: Record<string, string>;
}) {
  const t = useT();
  const headingId = useId();
  const refusalId = useId();
  const statusId = useId();
  // One picked show takes every turn itself: how often and how many say nothing.
  const oneShow = draft.seriesIds.length === 1 && draft.collectionIds.length === 0;
  const showsOnly =
    draft.filter.media_scope === "series" ||
    (draft.seriesIds.length > 0 && draft.collectionIds.length === 0);
  const showBegan = oneShow && airedShows.includes(draft.seriesIds[0]!);
  // Its start can be drawn again until it has aired.
  const startOpen = oneShow && draft.start === "random" && !showBegan;
  // Which way the dates ran, for coming back to them from another order.
  const [dateOrder, setDateOrder] = useState<TvOrdering>(
    isDate(draft.ordering) ? draft.ordering : "oldest_first",
  );
  const chosen: Choice = isDate(draft.ordering)
    ? "date"
    : moviesOnly && draft.ordering === "shuffle_shows"
      ? "shuffle"
      : (draft.ordering as Exclude<TvOrdering, "oldest_first" | "newest_first">);
  const gone = draft.ordering === "collection_order" && collectionOrder === false;
  const offered: Choice[] = [
    ...(moviesOnly ? [] : (["shuffle_shows"] as const)),
    "shuffle",
    "date",
    "added",
    ...(collectionOrder || draft.ordering === "collection_order"
      ? (["collection_order"] as const)
      : []),
  ];
  const refusal =
    refusals.ordering ??
    refusals.seed ??
    Object.entries(refusals).find(([key]) => key.startsWith("rotation"))?.[1] ??
    (gone ? t("web.admin.tv.builder.how.collectionGone") : undefined);
  const reshuffle = (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
      <Button
        type="button"
        variant="outline"
        size="sm"
        aria-describedby={statusId}
        onClick={() => onChange({ ...draft, seed: randomSeed() })}
      >
        <Shuffle className="size-3.5" aria-hidden="true" />
        {startOpen && chosen === "shuffle_shows"
          ? t("web.admin.tv.builder.how.redrawStart")
          : t("web.admin.tv.builder.order.reshuffle")}
      </Button>
      <p id={statusId} role="status" className="text-muted-foreground min-w-0 text-xs">
        {draft.seed !== null
          ? t("web.admin.tv.builder.how.reshuffled")
          : oneFixedOrder
            ? t("web.admin.tv.builder.how.fixedOrder")
            : startOpen && chosen === "shuffle_shows"
              ? ""
              : t("web.admin.tv.builder.how.freshOrder")}
      </p>
    </div>
  );

  /** What a choice does, said of what the channel holds. */
  const helpOf = (choice: Choice): MessageKey => {
    if (choice === "shuffle" && moviesOnly) return "web.admin.tv.builder.how.moviesOnlyHelp";
    if (choice === "shuffle" && showsOnly) return "web.admin.tv.builder.how.episodesOnlyHelp";
    if (choice === "shuffle_shows" && oneShow) return "web.admin.tv.builder.how.oneShowHelp";
    if (choice === "shuffle_shows" && showsOnly) return "web.admin.tv.builder.how.showsOnlyHelp";
    return CHOICE_TEXT[choice].help;
  };

  /** The settings of the chosen way, none for one that has none. */
  const settings: ReactNode =
    chosen === "shuffle_shows" ? (
      // One show that has begun plays on in order: there is nothing left to set.
      showBegan ? null : (
        <>
          <div className="grid gap-x-5 gap-y-4 md:grid-cols-3">
            {oneShow ? null : (
              <>
                <OptionSelect<TvBalance>
                  label={t("web.admin.tv.builder.how.balance")}
                  value={draft.balance}
                  options={[
                    { value: "equal", label: t("web.admin.tv.builder.how.balanceEqual") },
                    { value: "by_length", label: t("web.admin.tv.builder.how.balanceLength") },
                  ]}
                  help={
                    draft.balance === "equal"
                      ? showsOnly
                        ? t("web.admin.tv.builder.how.balanceEqualShows")
                        : t("web.admin.tv.builder.how.balanceEqualHelp")
                      : t("web.admin.tv.builder.how.balanceLengthHelp")
                  }
                  onChange={(balance) => onChange({ ...draft, balance })}
                />
                <OptionSelect<string>
                  label={t("web.admin.tv.builder.how.perTurn")}
                  value={String(draft.episodesPerTurn)}
                  options={Array.from({ length: MAX_EPISODES_PER_TURN }, (_, index) => ({
                    value: String(index + 1),
                    label: t("web.admin.tv.builder.how.episodes", {
                      count: index + 1,
                      count_text: numberText(index + 1),
                    }),
                  }))}
                  help={
                    oneFixedOrder
                      ? t("web.admin.tv.builder.how.perTurnLater")
                      : t("web.admin.tv.builder.how.perTurnHelp")
                  }
                  onChange={(count) => onChange({ ...draft, episodesPerTurn: Number(count) })}
                />
              </>
            )}
            <OptionSelect<TvShowStart>
              label={t("web.admin.tv.builder.how.start")}
              value={draft.start}
              options={[
                { value: "first", label: t("web.admin.tv.builder.how.startFirst") },
                { value: "random", label: t("web.admin.tv.builder.how.startRandom") },
              ]}
              help={t("web.admin.tv.builder.how.startHelp")}
              onChange={(start) => onChange({ ...draft, start })}
            />
          </div>
          {/* One show in episode order: there is nothing to draw but where it starts. */}
          {oneShow && !startOpen ? null : reshuffle}
        </>
      )
    ) : chosen === "shuffle" ? (
      reshuffle
    ) : chosen === "date" ? (
      <OptionSelect<TvOrdering>
        label={t("web.admin.tv.builder.how.direction")}
        value={draft.ordering}
        options={[
          { value: "oldest_first", label: t("web.admin.tv.builder.order.oldestFirst") },
          { value: "newest_first", label: t("web.admin.tv.builder.order.newestFirst") },
        ]}
        onChange={(ordering) => {
          setDateOrder(ordering);
          onChange({ ...draft, ordering });
        }}
      />
    ) : null;

  return (
    <section aria-labelledby={headingId} className="surface-panel min-w-0 rounded-2xl p-4 sm:p-5">
      <h2 id={headingId} className="text-base font-semibold">
        {t("web.admin.tv.builder.how.title")}
      </h2>
      <p className="text-muted-foreground mt-1 text-[0.8125rem]">
        {t("web.admin.tv.builder.how.help")}
      </p>
      <RadioGroup
        aria-labelledby={headingId}
        aria-describedby={refusal ? refusalId : undefined}
        value={chosen}
        className="mt-4 gap-2"
        onValueChange={(next) =>
          onChange({
            ...draft,
            ordering: next === "date" ? dateOrder : (next as TvOrdering),
          })
        }
      >
        {offered.map((choice) => (
          <div key={choice} className="grid gap-2">
            <RadioCardItem
              value={choice}
              label={t(CHOICE_TEXT[choice].name)}
              hint={t(helpOf(choice))}
            />
            {choice === chosen && choice === "collection_order" ? (
              <TvFieldError id={refusalId}>{refusal}</TvFieldError>
            ) : null}
            {choice === chosen && settings ? (
              <div className="grid gap-4 px-3.5 pt-2 pb-3 sm:ps-[2.625rem]">{settings}</div>
            ) : null}
          </div>
        ))}
      </RadioGroup>
      {chosen !== "collection_order" ? <TvFieldError id={refusalId}>{refusal}</TvFieldError> : null}
    </section>
  );
}
