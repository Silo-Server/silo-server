import type { ReactNode } from "react";
import { Ellipsis, RotateCcw } from "lucide-react";

import { TV_BULK_EDIT_LIMIT } from "@/api/v2/adminTv";
import { BulkSelectionCheckbox } from "@/components/BulkSelectionCheckbox";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { useT } from "@/i18n";
import { formatCount } from "@/lib/numberFormat";

import { counted, shownText } from "./live/liveText";

/** What is chosen of the Channels list, and what can be done with all of it at once. */
export function ChannelBulkBar({
  before,
  shown,
  chosenHere,
  chosen,
  elsewhere,
  matching,
  whole,
  settled,
  working,
  choiceLocked = working,
  atLimit,
  onPage,
  onWhole,
  onTurnOn,
  onTurnOff,
  onCollect,
  onNumber,
  onSourceNumbers,
  onDelete,
  onClear,
  label,
  children,
}: {
  /** Rows on the pages before this one. */
  before: number;
  /** Rows on this page, and how many of them are chosen. */
  shown: number;
  chosenHere: number;
  /** Channels chosen in all, and on other pages. */
  chosen: number;
  elsewhere: number;
  /** Channels the filter keeps. */
  matching: number;
  /** Everything the filter keeps is chosen as one. */
  whole: boolean;
  /** The list on screen is the one that was asked for. */
  settled: boolean;
  working: boolean;
  /** Nothing can be chosen or let go of: while an edit runs, unless the list keeps what is chosen meanwhile. */
  choiceLocked?: boolean;
  atLimit: boolean;
  onPage: (checked: boolean) => void;
  onWhole: () => void;
  onTurnOn: () => void;
  onTurnOff: () => void;
  onCollect: () => void;
  /** Left out where channels are not numbered. */
  onNumber?: () => void;
  /** Gives live channels back their source's numbers. Left out where none is live. */
  onSourceNumbers?: () => void;
  /** Left out where channels are not deleted, or would come back. */
  onDelete?: () => void;
  onClear: () => void;
  /** What the bar is called, where it is not the Channels page's. */
  label?: string;
  /** Said beside the count, such as what a whole choice covers. */
  children?: ReactNode;
}) {
  const t = useT();
  return (
    <div
      role="group"
      aria-label={label ?? t("web.admin.tv.channels.bulk.label")}
      className="flex min-h-9 flex-wrap items-center gap-2 text-sm"
    >
      <label className="flex items-center gap-2">
        <BulkSelectionCheckbox
          label={t("web.admin.tv.channels.bulk.selectAll")}
          selected={shown > 0 && chosenHere === shown}
          partial={chosenHere > 0 && chosenHere < shown}
          // An edit on its way is of what was chosen when it was sent.
          disabled={shown === 0 || !settled || choiceLocked}
          onSelectionChange={onPage}
        />
        <span aria-hidden="true">{t("web.admin.tv.channels.bulk.selectAll")}</span>
      </label>
      {/* Nothing is announced of a list that is still on its way. */}
      <span
        role="status"
        aria-busy={!settled}
        className="text-muted-foreground flex flex-wrap gap-x-2"
      >
        <span>
          {!settled && !whole && chosen === 0
            ? null
            : chosen > 0
              ? t("web.admin.tv.channels.bulk.selected", {
                  count: chosen,
                  count_text: formatCount(chosen),
                })
              : shownText(t, before, shown, matching)}
        </span>
        {elsewhere > 0 ? (
          <span>
            {t("web.admin.tv.channels.bulk.selectedElsewhere", {
              count: elsewhere,
              count_text: formatCount(elsewhere),
            })}
          </span>
        ) : null}
        {atLimit ? (
          <span>
            {t("web.admin.tv.channels.bulk.limit", {
              limit: formatCount(TV_BULK_EDIT_LIMIT),
            })}
          </span>
        ) : null}
      </span>
      {children}
      {/* More channels than this page shows: all of them can be chosen as one, by the filter. */}
      {!whole && settled && shown > 0 && matching > shown ? (
        <Button type="button" variant="ghost" size="sm" disabled={choiceLocked} onClick={onWhole}>
          {t("web.admin.tv.live.channels.chooseAll", {
            count: matching,
            count_text: formatCount(matching),
          })}
        </Button>
      ) : null}
      {/* Acted on only when the list on screen is the one that was asked for. */}
      {chosen > 0 && settled ? (
        <span className="flex flex-wrap gap-2">
          <Button type="button" size="sm" variant="outline" disabled={working} onClick={onTurnOn}>
            {t("web.admin.tv.channels.bulk.turnOn")}
          </Button>
          <Button type="button" size="sm" variant="outline" disabled={working} onClick={onTurnOff}>
            {t("web.admin.tv.channels.bulk.turnOff")}
          </Button>
          {!whole && (
            <Button
              type="button"
              size="sm"
              variant="outline"
              disabled={working}
              onClick={onCollect}
            >
              {t("web.admin.tv.live.channels.addToCollection")}
            </Button>
          )}
          {onNumber && (
            <Button type="button" size="sm" variant="outline" disabled={working} onClick={onNumber}>
              {t("web.admin.tv.channels.arrange.move", counted(chosen))}
            </Button>
          )}
          {onDelete && (
            <Button type="button" size="sm" variant="outline" disabled={working} onClick={onDelete}>
              {t("web.admin.tv.channels.bulk.delete")}
            </Button>
          )}
          {onSourceNumbers && (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button
                  type="button"
                  size="icon-sm"
                  variant="outline"
                  disabled={working}
                  aria-label={t("web.admin.tv.channels.bulk.more")}
                >
                  <Ellipsis aria-hidden="true" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent>
                <DropdownMenuItem onSelect={onSourceNumbers}>
                  <RotateCcw aria-hidden="true" />
                  {t("web.admin.tv.channels.arrange.source")}
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          )}
          <Button type="button" size="sm" variant="ghost" disabled={choiceLocked} onClick={onClear}>
            {t("web.admin.tv.live.channels.clear")}
          </Button>
        </span>
      ) : null}
    </div>
  );
}
