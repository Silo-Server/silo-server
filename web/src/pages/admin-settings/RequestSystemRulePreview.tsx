import { useId } from "react";

import type { RequestRulePreview } from "@/api/requestRules";
import type { RequestRouteMediaType } from "@/api/v2/adminRequests";
import { useRequestRulePreview } from "@/hooks/queries/admin/requestRules";
import { useT } from "@/i18n";

import type { RulesOfTypeProps } from "./RequestSystemRules";
import { TriedResult, TryTitle, type TriedTitle } from "./RequestTryTitle";
import { factsSentence, traceMisses, triedTitleText } from "./requestRoutingModel";

interface PreviewProps extends RulesOfTypeProps {
  mediaType: RequestRouteMediaType;
}

/** Try a title: which saved rules it matches, and what the plugin would do with a request. */
export function RequestSystemRulePreview(props: PreviewProps) {
  const t = useT();
  return (
    <TryTitle
      mediaType={props.mediaType}
      users={props.lookups.users}
      caption={t("web.admin.settings.requests.rules.tryCaption")}
    >
      {(tried) => <Tried {...props} tried={tried} />}
    </TryTitle>
  );
}

function Tried({ tried, ...props }: PreviewProps & { tried: TriedTitle }) {
  const preview = useRequestRulePreview(
    props.mediaType,
    tried.title.tmdb_id,
    tried.requesterUserId,
  );
  return (
    <TriedResult query={preview}>
      {(data) => <PreviewResult {...props} tried={tried} preview={data} />}
    </TriedResult>
  );
}

function PreviewResult({
  mediaType,
  plugin,
  rules,
  names,
  tried,
  preview,
}: PreviewProps & { tried: TriedTitle; preview: RequestRulePreview }) {
  const t = useT();
  const headingId = useId();
  const { facts } = preview;

  function decider(ruleId: string | undefined) {
    const index = preview.rules.findIndex((rule) => rule.rule_id === ruleId);
    if (index === -1) return undefined;
    return t("web.admin.settings.requests.preview.deciderRule", {
      number: index + 1,
      rule: preview.rules[index]!.name,
    });
  }

  function trace(rule: RequestRulePreview["rules"][number], index: number): string {
    if (!rule.enabled) {
      return t("web.admin.settings.requests.model.trace.offLine", { rule: rule.name });
    }
    const line = { number: String(index + 1), rule: rule.name };
    if (rule.unmet_conditions.length === 0) {
      return t("web.admin.settings.requests.rules.traceMatch", line);
    }
    const conditions = rules.find((listed) => listed.id === rule.rule_id)?.conditions;
    const misses = conditions
      ? traceMisses(rule.unmet_conditions, conditions, {
          facts,
          mediaType,
          names,
          requesterUserId: tried.requesterUserId,
        })
      : rule.unmet_conditions;
    return t("web.admin.settings.requests.model.trace.missLine", {
      ...line,
      misses: misses.join("; "),
    });
  }

  return (
    <div className="space-y-2">
      <p className="font-medium">{triedTitleText(tried.title)}</p>
      <p className="text-muted-foreground text-xs">{factsSentence(facts, mediaType)}</p>
      {preview.described ? (
        <ul className="list-none space-y-1">
          {preview.outcomes.map((outcome, index) => {
            const by = decider(outcome.rule_id);
            return (
              <li key={index} dir="auto" className="wrap-anywhere">
                {t("web.admin.settings.requests.preview.tierLine", {
                  tier: outcome.label,
                  outcome: by
                    ? t("web.admin.settings.requests.preview.outcomeDecidedBy", {
                        destination: outcome.detail,
                        decider: by,
                      })
                    : outcome.detail,
                  label: (chunks) => <span className="font-medium">{chunks}</span>,
                })}
              </li>
            );
          })}
        </ul>
      ) : (
        <p>{t("web.admin.settings.requests.rules.outcomeUnknown", { plugin })}</p>
      )}
      {preview.rules.length > 0 ? (
        <div className="text-muted-foreground text-xs">
          <p id={headingId} className="font-medium">
            {t("web.admin.settings.requests.preview.howDecided")}
          </p>
          <ol aria-labelledby={headingId} className="mt-1 list-none space-y-0.5">
            {preview.rules.map((rule, index) => (
              <li key={rule.rule_id}>{trace(rule, index)}</li>
            ))}
          </ol>
        </div>
      ) : null}
    </div>
  );
}
