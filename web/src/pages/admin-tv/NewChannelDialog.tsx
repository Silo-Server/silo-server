import { useRef } from "react";
import {
  Building2,
  CalendarRange,
  Layers,
  LayoutGrid,
  ListVideo,
  Shuffle,
  Tag,
  Tv,
  User,
  type LucideIcon,
} from "lucide-react";
import { useNavigate } from "react-router";

import { StepDialog } from "@/components/calm/StepDialog";
import { Button } from "@/components/ui/button";
import { useT, type MessageKey } from "@/i18n";

import { NEW_CHANNEL_PATH, type ChannelPreset, type NewChannelState } from "./channelPresets";

interface Card {
  preset: ChannelPreset;
  icon: LucideIcon;
  title: MessageKey;
  help: MessageKey;
}

const CATALOG: readonly Card[] = [
  {
    preset: "series",
    icon: Tv,
    title: "web.admin.tv.builder.preset.series",
    help: "web.admin.tv.builder.preset.seriesHelp",
  },
  {
    preset: "genre",
    icon: Tag,
    title: "web.admin.tv.builder.preset.genre",
    help: "web.admin.tv.builder.preset.genreHelp",
  },
  {
    preset: "decade",
    icon: CalendarRange,
    title: "web.admin.tv.builder.preset.decade",
    help: "web.admin.tv.builder.preset.decadeHelp",
  },
  {
    preset: "person",
    icon: User,
    title: "web.admin.tv.builder.preset.person",
    help: "web.admin.tv.builder.preset.personHelp",
  },
  {
    preset: "studio",
    icon: Building2,
    title: "web.admin.tv.builder.preset.studio",
    help: "web.admin.tv.builder.preset.studioHelp",
  },
  {
    preset: "library",
    icon: Shuffle,
    title: "web.admin.tv.builder.preset.library",
    help: "web.admin.tv.builder.preset.libraryHelp",
  },
];
const COLLECTIONS: readonly Card[] = [
  {
    preset: "collection",
    icon: Layers,
    title: "web.admin.tv.builder.preset.collection",
    help: "web.admin.tv.builder.preset.collectionHelp",
  },
  {
    preset: "list",
    icon: ListVideo,
    title: "web.admin.tv.builder.preset.list",
    help: "web.admin.tv.builder.preset.listHelp",
  },
];

/**
 * New channel: pick what kind of channel to start from. Each choice opens the
 * builder with that kind's rule or source in place and the one value left to
 * choose in focus; "Start blank" opens it empty. Nothing is created here.
 */
export function NewChannelDialog({
  onClose,
  onBulk,
}: {
  onClose: () => void;
  /** Opens "One channel per genre" in this dialog's place. */
  onBulk: () => void;
}) {
  const navigate = useNavigate();
  return (
    <ChannelPresetDialog
      onClose={onClose}
      onBulk={onBulk}
      onPick={(preset) =>
        navigate(NEW_CHANNEL_PATH, { state: { preset } satisfies NewChannelState })
      }
    />
  );
}

export function ChannelPresetDialog({
  onClose,
  onBulk,
  onPick: start,
  title,
}: {
  onClose: () => void;
  onBulk?: () => void;
  onPick: (preset?: ChannelPreset) => void;
  title?: string;
}) {
  const t = useT();
  const first = useRef<HTMLButtonElement>(null);

  const group = (heading: MessageKey, cards: readonly Card[], leads: boolean) => (
    <section className="grid gap-2.5">
      <h3 className="text-muted-foreground text-xs font-semibold tracking-wider uppercase">
        {t(heading)}
      </h3>
      <ul className="grid gap-2.5 sm:grid-cols-2 lg:grid-cols-3">
        {cards.map((card, index) => (
          <li key={card.preset}>
            <button
              ref={leads && index === 0 ? first : undefined}
              type="button"
              data-preset={card.preset}
              className="border-border hover:bg-surface-hover focus-visible:ring-ring/60 flex h-full min-h-[4.5rem] w-full items-start gap-3 rounded-2xl border p-3.5 text-start outline-none focus-visible:ring-2"
              onClick={() => start(card.preset)}
            >
              <span className="bg-secondary grid size-9 shrink-0 place-items-center rounded-lg">
                <card.icon className="size-[18px]" aria-hidden="true" />
              </span>
              <span className="min-w-0">
                <span className="block text-sm font-semibold">{t(card.title)}</span>
                <span className="text-muted-foreground mt-0.5 block text-[0.8125rem] leading-snug">
                  {t(card.help)}
                </span>
              </span>
            </button>
          </li>
        ))}
      </ul>
    </section>
  );

  return (
    <StepDialog
      size="choice"
      onClose={onClose}
      onOpenFocus={() => first.current?.focus()}
      title={title ?? t("web.admin.tv.builder.preset.title")}
      description={t("web.admin.tv.builder.preset.description")}
      actions={
        <Button type="button" onClick={() => start()}>
          {t("web.admin.tv.builder.preset.blank")}
        </Button>
      }
    >
      <div className="grid gap-5 overflow-y-auto px-5 pb-5 sm:px-7">
        {group("web.admin.tv.builder.preset.fromCatalog", CATALOG, true)}
        {group("web.admin.tv.builder.preset.fromCollections", COLLECTIONS, false)}
        {onBulk ? (
          <section className="grid gap-2.5">
            <h3 className="text-muted-foreground text-xs font-semibold tracking-wider uppercase">
              {t("web.admin.tv.builder.preset.several")}
            </h3>
            <button
              type="button"
              data-preset="bulk"
              className="border-border hover:bg-surface-hover focus-visible:ring-ring/60 flex min-h-[4.5rem] items-start gap-3 rounded-2xl border p-3.5 text-start outline-none focus-visible:ring-2 sm:max-w-sm"
              onClick={onBulk}
            >
              <span className="bg-secondary grid size-9 shrink-0 place-items-center rounded-lg">
                <LayoutGrid className="size-[18px]" aria-hidden="true" />
              </span>
              <span className="min-w-0">
                <span className="block text-sm font-semibold">
                  {t("web.admin.tv.builder.bulk.title")}
                </span>
                <span className="text-muted-foreground mt-0.5 block text-[0.8125rem] leading-snug">
                  {t("web.admin.tv.builder.preset.bulkHelp")}
                </span>
              </span>
            </button>
          </section>
        ) : null}
      </div>
    </StepDialog>
  );
}
