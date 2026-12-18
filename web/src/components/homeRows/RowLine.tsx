import { Children, type ReactNode } from "react";
import { Star, type LucideIcon } from "lucide-react";
import { ListRow, MetaDot, type ListRowProps } from "@/components/calm/ListRow";
import { PosterPeek } from "@/components/calm/PosterPeek";
import type { PeekRequest } from "@/components/calm/usePeekLimiter";
import { LineTitle } from "@/components/TitleLine";
import { rowKindGroup } from "@/lib/homeRows/catalog";
import { holdsCollections } from "@/lib/sectionTypes";
import {
  collapsedRowText,
  rowSwitchLabel,
  titleCount,
  type DescriptionPart,
} from "@/lib/homeRows/describe";
import type { HomeRow, PageRef, Surface } from "@/lib/homeRows/types";
import { useServerRichText, useT } from "@/i18n";
import { homeRowTitleKey, useHomeRowTitle } from "@/lib/sectionTitle";
import type { MessageKey } from "@/locales/keys";
import { GROUP_ICONS } from "./rowIcons";
import { RowOriginBadge } from "./RowOriginBadge";

/** Default server row titles that embed a library or title name inside translated words. */
const TITLE_LINE_ARG: Partial<Record<MessageKey, string>> = {
  "home.section.becauseYouWatchedTitle": "title",
  "home.section.recentlyAddedIn": "library",
  "home.section.recentlyReleasedIn": "library",
  "home.section.recentlyReleasedEpisodesIn": "library",
};

function WrappingTitleParts({ children }: { children: ReactNode }) {
  return Children.map(children, (part) =>
    typeof part === "string" ? (
      <span className="line-clamp-2 max-w-full shrink-0 overflow-hidden text-ellipsis whitespace-pre-wrap">
        {part}
      </span>
    ) : (
      part
    ),
  );
}

function splitEmbeddedTitle(serverEnglish: string, embeddedName: string): ReactNode | undefined {
  if (!embeddedName || !serverEnglish.endsWith(embeddedName)) return undefined;
  const idx = serverEnglish.length - embeddedName.length;
  const parts: ReactNode[] = [];
  if (idx > 0) parts.push(serverEnglish.slice(0, idx));
  parts.push(
    <LineTitle key="embedded" className="basis-[6em]">
      {embeddedName}
    </LineTitle>,
  );
  return parts;
}

export interface RowLineProps extends Pick<
  ListRowProps,
  "handleProps" | "selection" | "menu" | "onOpen" | "ref" | "style" | "dragging" | "highlighted"
> {
  row: HomeRow;
  surface: Surface;
  page: PageRef;
  pageLabel: string;
  description: DescriptionPart[];
  /** The row's icon; its kind's group icon when absent. */
  icon?: LucideIcon;
  /** Where the row's poster peek comes from; null keeps its icon. */
  peek: PeekRequest | null;
  switchDisabled?: boolean;
  /**
   * The row is the page's hero banner (its first shown hero) and an admin kept
   * it off the apps. A later hero reaches the apps as a regular row, so only
   * the banner is tagged web only.
   */
  webOnlyBanner?: boolean;
  onShownChange: (shown: boolean) => void;
}

function Description({ parts }: { parts: DescriptionPart[] }) {
  return parts.map((part, index) => {
    if (typeof part === "string") return part;
    if ("warning" in part)
      return (
        <span key={index} className="text-warning font-medium">
          {part.warning}
        </span>
      );
    return (
      <b key={index} className="text-foreground font-medium">
        {part.strong}
      </b>
    );
  });
}

/**
 * One Home row in the list. Off (admin) and hidden (profile) rows collapse to
 * a dashed line.
 */
export function RowLine({
  row,
  surface,
  page,
  pageLabel,
  description,
  icon,
  peek,
  switchDisabled,
  webOnlyBanner = false,
  onShownChange,
  ...rest
}: RowLineProps) {
  const t = useT();
  const rowTitle = useHomeRowTitle();
  const serverRichText = useServerRichText();
  const keyed = homeRowTitleKey(row);
  const titleArg = keyed ? TITLE_LINE_ARG[keyed.key as MessageKey] : undefined;
  const embeddedName = titleArg ? keyed?.args?.[titleArg] : undefined;
  let titleNode: ReactNode | undefined;
  if (keyed && titleArg && typeof embeddedName === "string") {
    const rich =
      serverRichText(keyed.key, keyed.args, {
        [titleArg]: <LineTitle className="basis-[6em]">{embeddedName}</LineTitle>,
      }) ?? splitEmbeddedTitle(row.title, embeddedName);
    if (rich !== undefined) {
      titleNode = <WrappingTitleParts>{rich}</WrappingTitleParts>;
    }
  }
  return (
    <ListRow
      {...rest}
      id={row.id}
      title={rowTitle(row)}
      titleNode={titleNode}
      // A name someone typed can be in either script; the server's own titles are translated.
      titleDir={keyed ? undefined : "auto"}
      collapsed={!row.shown}
      collapsedText={collapsedRowText(surface, page, pageLabel)}
      art={<PosterPeek icon={icon ?? GROUP_ICONS[rowKindGroup(row.sectionType)]} request={peek} />}
      tags={
        <>
          {row.hero ? (
            <span className="bg-warning/15 text-warning ring-warning/30 inline-flex h-[22px] shrink-0 items-center gap-1 rounded-full px-2 text-xs font-semibold ring-1 ring-inset max-sm:hidden">
              <Star className="size-3" aria-hidden />
              {webOnlyBanner
                ? t("web.home.rows.line.heroBannerWebOnly")
                : t("web.home.rows.line.heroBanner")}
            </span>
          ) : null}
          {surface === "profile" ? (
            <RowOriginBadge origin={row.own ? "yours" : "server"} className="max-sm:hidden" />
          ) : null}
        </>
      }
      meta={
        <>
          {row.hero ? (
            // Phones have no room for the tag next to the name.
            <span className="text-warning font-semibold sm:hidden">
              <Star className="me-1 inline size-3 align-[-1px]" aria-hidden />
              {/* The short label fits the phone line, which the description shares. */}
              {webOnlyBanner
                ? t("web.home.rows.line.webOnlyHero")
                : t("web.home.rows.line.heroBanner")}
              <MetaDot />
            </span>
          ) : null}
          {surface === "profile" ? (
            // Phones have no room for the tag next to the name.
            <span className="sm:hidden">
              <span className={row.own ? "text-info font-semibold" : "text-foreground font-medium"}>
                {row.own ? t("web.home.rows.line.yours") : t("web.home.rows.line.server")}
              </span>
              <MetaDot />
            </span>
          ) : null}
          <Description parts={description} />
          {/* A row of collections has no title limit; its description counts its collections. */}
          {!holdsCollections(row.sectionType) && row.itemLimit > 0 ? (
            <>
              <MetaDot />
              {titleCount(row.itemLimit)}
            </>
          ) : null}
        </>
      }
      shown={{
        checked: row.shown,
        disabled: switchDisabled,
        label: rowSwitchLabel(surface, row, page, pageLabel),
        onChange: onShownChange,
      }}
    />
  );
}
