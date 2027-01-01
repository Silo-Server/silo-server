import { useId, type ComponentProps, type ReactNode } from "react";

import type { AdminTvScheduleRule } from "@/api/v2/adminTv";
import { RuleBuilder, type RuleBuilderWords } from "@/components/homeRows/addRow/RuleBuilder";
import { numberText, useT } from "@/i18n";

import { ChannelEpisodesField } from "./ChannelEpisodesField";
import { ChannelOrderField } from "./ChannelOrderField";
import { ChannelPreviewPane, type PreviewChannel } from "./ChannelPreviewPane";
import {
  collectionOrderAllowed,
  completeGroups,
  playsNothingUntilSaved,
  repeatsOneOrder,
  ruleChanged,
  selectsNothing,
  sourceCollections,
  TV_MEDIA_SCOPES,
  unfinishedRuleCount,
  withoutGoneLibraries,
  type RuleDraft,
} from "./channelRule";
import { ChannelSourcesField, type SourceCollectionsRead } from "./ChannelSourcesField";
import { ChannelVersionsField } from "./ChannelVersionsField";
import { TvFieldError } from "./tvPresentation";

/** The ids of the controls a preset or the save bar sends focus to. */
export interface PlaysIds {
  sources: string;
  libraries: string;
  rules: string;
}

/**
 * The shared rule builder's words for a channel: it says "Play", and offers
 * the kinds of titles a channel can play (movies and shows, movies, shows).
 */
const CHANNEL_WORDS: RuleBuilderWords = {
  label: "web.admin.tv.rule.whatChannelPlays",
  empty: "web.admin.tv.builder.what.noFilters",
  sentence: {
    named: "web.admin.tv.rule.sentenceNamed",
    picked: "web.admin.tv.rule.sentencePicked",
    all: "web.admin.tv.rule.sentenceAll",
  },
  scopes: TV_MEDIA_SCOPES,
};

/**
 * What a channel plays and how it plays it, under the live preview of both.
 * The preview stays in view while either is changed.
 */
export function ChannelPlaysPanel({
  draft,
  onChange,
  channelId,
  airing,
  stored,
  firstSeed,
  guideMinSeconds,
  channel,
  libraries,
  goneLibraries,
  allLibrariesGone,
  collections,
  listsFirst,
  refusals,
  ids,
  disabled,
}: {
  draft: RuleDraft;
  onChange: (next: RuleDraft) => void;
  /** The channel, once it exists: the preview goes on from what it airs. */
  channelId: string | undefined;
  /** The stored channel is on, so its shows have begun. */
  airing: boolean;
  stored: AdminTvScheduleRule | undefined;
  firstSeed: number;
  guideMinSeconds: number;
  channel: PreviewChannel;
  /** The libraries that hold video, and any the rule already names. */
  libraries: Array<{ id: number; name: string; type: string }>;
  /** Libraries the rule names that were deleted. The picker counts them but has no names for them. */
  goneLibraries: readonly number[];
  /** They are all it names: it plays nothing until another is chosen. */
  allLibrariesGone: boolean;
  collections: SourceCollectionsRead;
  listsFirst: boolean;
  /** The server's refusals of the last save, and the page's own, keyed by the member they name. */
  refusals: Record<string, string>;
  ids: PlaysIds;
  disabled: boolean;
}) {
  const known = sourceCollections(collections.data);
  const resaving = playsNothingUntilSaved(stored, known);
  return (
    <ChannelPlayFields
      preview={
        <ChannelPreviewPane
          draft={withoutGoneLibraries(draft, goneLibraries)}
          librariesGone={allLibrariesGone}
          channelId={channelId}
          stored={stored}
          firstSeed={firstSeed}
          guideMinSeconds={guideMinSeconds}
          resaving={resaving}
          channel={channel}
        />
      }
      draft={draft}
      onChange={onChange}
      libraries={libraries}
      goneLibraries={goneLibraries}
      collectionOrder={known && collectionOrderAllowed(draft, known)}
      airedShows={airing ? (stored?.sources.series_ids ?? []) : []}
      oneFixedOrder={repeatsOneOrder(stored) && !ruleChanged(draft, stored) && !resaving}
      refusals={refusals}
      ids={ids}
      disabled={disabled}
    >
      <ChannelVersionsField
        value={draft.versions}
        onChange={(versions) => onChange({ ...draft, versions })}
        refusal={refusalOf(refusals, "versions")}
      />
      <ChannelSourcesField
        draft={draft}
        onChange={onChange}
        collections={collections}
        listsFirst={listsFirst}
        refusals={refusals}
        inputId={ids.sources}
      />
    </ChannelPlayFields>
  );
}

/** The refusal of a member, or of anything inside it. */
function refusalOf(refusals: Record<string, string>, member: string) {
  return Object.entries(refusals).find(([key]) => key.startsWith(member))?.[1];
}

/** Shared schedule controls. The caller supplies source discovery and the preview. */
export function ChannelPlayFields({
  preview,
  draft,
  onChange,
  libraries,
  goneLibraries = [],
  collectionOrder,
  airedShows,
  oneFixedOrder,
  refusals,
  ids,
  disabled,
  children,
  renderValue,
}: {
  draft: RuleDraft;
  onChange: (next: RuleDraft) => void;
  libraries: Array<{ id: number; name: string; type?: string }>;
  /** Libraries the rule names that the picker no longer lists. */
  goneLibraries?: readonly number[];
  collectionOrder: boolean | undefined;
  airedShows?: readonly string[];
  oneFixedOrder?: boolean;
  refusals: Record<string, string>;
  ids: PlaysIds;
  disabled: boolean;
  preview: ReactNode;
  children: ReactNode;
  renderValue?: ComponentProps<typeof RuleBuilder>["renderValue"];
}) {
  const t = useT();
  const headingId = useId();
  const refusalId = useId();
  const unfinished = unfinishedRuleCount(draft.filter);
  const allLibrariesGone =
    goneLibraries.length > 0 && goneLibraries.length === draft.filter.library_ids.length;
  const episodesRefusal = refusalOf(refusals, "episodes");
  // Movies by the rule's own words, or because the libraries it names hold nothing else.
  const named = libraries.filter((library) => draft.filter.library_ids.includes(library.id));
  const moviesOnly =
    draft.filter.media_scope === "movie" ||
    (named.length > 0 &&
      named.length === draft.filter.library_ids.length &&
      named.every((library) =>
        ["movie", "movies"].includes((library.type ?? "").trim().toLowerCase()),
      ));
  const picked = draft.collectionIds.length + draft.seriesIds.length > 0;

  return (
    <div className="grid min-w-0 grid-cols-[minmax(0,1fr)] gap-5">
      {preview}
      {/* Off while a save runs: its answer replaces the inputs. */}
      <fieldset
        disabled={disabled}
        // A control reached by keyboard stops clear of the preview above and the save bar below.
        className="grid min-w-0 grid-cols-[minmax(0,1fr)] gap-5 [&_:is(button,input,summary,a)]:scroll-mt-52 [&_:is(button,input,summary,a)]:scroll-mb-28"
      >
        <section
          aria-labelledby={headingId}
          className="surface-panel grid min-w-0 grid-cols-[minmax(0,1fr)] content-start gap-4 rounded-2xl p-4 sm:p-5"
        >
          <h2 id={headingId} className="text-base font-semibold">
            {t("web.admin.tv.builder.what.title")}
          </h2>
          {children}
          <div id={ids.rules} className="border-border/70 grid gap-3 border-t pt-4">
            <div>
              <h3 className="text-sm font-semibold">{t("web.admin.tv.builder.what.filters")}</h3>
              <p className="text-muted-foreground mt-0.5 text-[0.8125rem]">
                {picked
                  ? completeGroups(draft.filter).length > 0
                    ? t("web.admin.tv.builder.what.filtersPicked")
                    : t("web.admin.tv.builder.what.filtersOptional")
                  : selectsNothing(draft)
                    ? t("web.admin.tv.builder.what.filtersNone")
                    : t("web.admin.tv.builder.what.filtersAll")}
              </p>
            </div>
            {goneLibraries.length > 0 ? (
              <p
                role="status"
                className="border-warning/40 bg-warning/10 rounded-xl border p-3 text-sm"
              >
                {t(
                  allLibrariesGone
                    ? "web.admin.tv.builder.plays.librariesGone"
                    : "web.admin.tv.builder.plays.someLibrariesGone",
                )}
              </p>
            ) : null}
            <RuleBuilder
              words={CHANNEL_WORDS}
              renderValue={renderValue}
              value={draft.filter}
              libraries={libraries}
              librariesId={ids.libraries}
              allLibrariesLabel={t("web.admin.tv.builder.plays.allLibraries")}
              onChange={(filter) =>
                // A library picked replaces the deleted ones. With none left picked they stay
                // until one is, or "all" is: an empty list plays from every library.
                onChange(
                  filter.library_ids.join() === draft.filter.library_ids.join()
                    ? { ...draft, filter }
                    : withoutGoneLibraries({ ...draft, filter }, goneLibraries),
                )
              }
            />
            {unfinished > 0 ? (
              <p role="status" className="text-muted-foreground text-xs">
                {t("web.admin.tv.builder.plays.unfinished", {
                  count: unfinished,
                  count_text: numberText(unfinished),
                })}
              </p>
            ) : null}
            <TvFieldError id={refusalId}>{refusalOf(refusals, "filter")}</TvFieldError>
          </div>
          {!moviesOnly || episodesRefusal ? (
            <ChannelEpisodesField draft={draft} onChange={onChange} refusal={episodesRefusal} />
          ) : null}
        </section>
        <ChannelOrderField
          draft={draft}
          onChange={onChange}
          collectionOrder={collectionOrder}
          airedShows={airedShows}
          moviesOnly={moviesOnly}
          oneFixedOrder={oneFixedOrder}
          refusals={refusals}
        />
      </fieldset>
    </div>
  );
}
