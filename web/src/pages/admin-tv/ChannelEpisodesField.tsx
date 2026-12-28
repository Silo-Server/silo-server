import { useId } from "react";

import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";

import { draftMentions, type RuleDraft } from "./channelRule";
import { PanelSummary } from "./PanelSummary";
import { RefusableSection, TvFieldError } from "./tvPresentation";

/** Which episodes of the channel's shows play. Closed, it says what is chosen. */
export function ChannelEpisodesField({
  draft,
  onChange,
  refusal,
}: {
  draft: RuleDraft;
  onChange: (next: RuleDraft) => void;
  refusal?: string;
}) {
  const t = useT();
  const id = useId();
  const words = draftMentions(draft);
  const facts = [
    ...(draft.skipSpecials ? [t("web.admin.tv.builder.episodes.noSpecials")] : []),
    ...(words.length > 0
      ? [t("web.admin.tv.builder.episodes.mentioning", { words: joinList(words) })]
      : []),
  ];
  return (
    <RefusableSection
      className="group border-border/70 border-t pt-4"
      refused={refusal !== undefined}
    >
      <PanelSummary
        title={t("web.admin.tv.builder.episodes.title")}
        facts={facts.length > 0 ? facts : [t("web.admin.tv.builder.episodes.all")]}
      />
      <div className="mt-3 grid gap-4">
        <Label className="w-fit">
          <Switch
            checked={!draft.skipSpecials}
            onCheckedChange={(include) => onChange({ ...draft, skipSpecials: !include })}
          />
          {t("web.admin.tv.builder.episodes.specials")}
        </Label>
        <div className="space-y-1.5">
          <Label htmlFor={id}>{t("web.admin.tv.builder.episodes.only")}</Label>
          <Input
            id={id}
            value={draft.mentions}
            autoComplete="off"
            maxLength={400}
            className="max-w-md"
            placeholder={t("web.admin.tv.builder.episodes.onlyExample")}
            aria-describedby={`${id}-help`}
            onChange={(event) => onChange({ ...draft, mentions: event.target.value })}
          />
          <p id={`${id}-help`} className="text-muted-foreground text-xs">
            {t("web.admin.tv.builder.episodes.onlyHelp")}
          </p>
        </div>
        <TvFieldError id={`${id}-refusal`}>{refusal}</TvFieldError>
      </div>
    </RefusableSection>
  );
}
