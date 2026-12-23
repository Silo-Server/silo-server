import { useState } from "react";
import { Plus } from "lucide-react";

import type { RequestSystemRef } from "@/api/adminRequestSystem";
import type { RequestRuleList, RequestRuleListing, RequestRuleMediaType } from "@/api/requestRules";
import type { RequestRouteConditions, RequestRouteMediaType } from "@/api/v2/adminRequests";
import { v2ErrorText } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent } from "@/components/ui/dialog";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import {
  useDeleteRequestRule,
  useReorderRequestRules,
  useRequestRules,
  useToggleRequestRule,
} from "@/hooks/queries/admin/requestRules";
import { useT, type Translate } from "@/i18n";

import { FieldGroup } from "./FieldGroup";
import { RequestRuleList as RuleList, RuleWarning } from "./RequestRuleList";
import { RulePresetPicker } from "./RequestRulePresets";
import { EditRequestRule, NewRequestRule } from "./RequestSystemRuleEditor";
import { RequestSystemRulePreview } from "./RequestSystemRulePreview";
import { ruleSentence } from "./requestRoutingModel";
import { adminLanguage, presetsInUse, RULE_PRESET_IDS, rulePreset } from "./requestRoutingPresets";
import { useHighlightedRule } from "./useHighlightedRule";
import { useRuleLookups } from "./useRuleLookups";

/** Whether Silo itself knows the type: its titles can be looked up, and common rules fit it. */
function isKnownType(mediaType: string): mediaType is RequestRouteMediaType {
  return mediaType === "movie" || mediaType === "series";
}

function typeLabel(t: Translate, type: RequestRuleMediaType): string {
  if (type.media_type === "movie") return t("web.admin.settings.requests.routing.movies");
  if (type.media_type === "series") return t("web.admin.settings.requests.routing.series");
  return type.name || type.media_type;
}

/**
 * An administrator's rules for the plugin that runs requests: for each type of
 * title, what the rules match and set, in order, and a way to try a title.
 * Shows nothing while the plugin takes no rules.
 */
export function RequestSystemRulesGroup({
  system,
  plugin,
  requestsEnabled,
}: {
  system: RequestSystemRef;
  /** The plugin's name. */
  plugin: string;
  /** The saved request switch; undefined until the settings have loaded. */
  requestsEnabled: boolean | undefined;
}) {
  const t = useT();
  const query = useRequestRules(system);
  const list = query.data;
  if (query.isPending || (list && !list.supported)) return null;
  return (
    <FieldGroup
      label={t("web.admin.settings.requests.rules.label")}
      description={list ? t("web.admin.settings.requests.rules.description") : undefined}
    >
      {list ? (
        <RulesByType
          system={system}
          plugin={plugin}
          list={list}
          fetching={query.isFetching}
          requestsEnabled={requestsEnabled}
        />
      ) : (
        <div className="flex flex-wrap items-center gap-3 py-3.5">
          <p role="alert" className="text-destructive text-sm">
            {v2ErrorText(query.error, t("web.admin.settings.requests.rules.loadFailed"))}
          </p>
          <Button type="button" size="sm" variant="outline" onClick={() => void query.refetch()}>
            {t("common.retry")}
          </Button>
        </div>
      )}
    </FieldGroup>
  );
}

function RulesByType({
  system,
  plugin,
  list,
  fetching,
  requestsEnabled,
}: {
  system: RequestSystemRef;
  plugin: string;
  list: RequestRuleList;
  fetching: boolean;
  requestsEnabled: boolean | undefined;
}) {
  const t = useT();
  const types = list.media_types;
  const [chosen, setChosen] = useState("");
  const { names, lookupsFor } = useRuleLookups(requestsEnabled);
  // A type can go away with the plugin's settings.
  const tab = types.some((type) => type.media_type === chosen) ? chosen : types[0]?.media_type;

  const panel = (type: RequestRuleMediaType) => {
    const ofType = {
      type,
      plugin,
      rules: list.rules.filter((rule) => rule.media_type === type.media_type),
      names,
      lookups: lookupsFor(type.media_type),
    };
    return (
      <>
        <RulesOfType {...ofType} system={system} fetching={fetching} />
        {type.requestable && isKnownType(type.media_type) ? (
          <RequestSystemRulePreview {...ofType} mediaType={type.media_type} />
        ) : null}
      </>
    );
  };

  return (
    <div className="space-y-3 pt-3">
      {!list.described && list.rules.length > 0 ? (
        <ul className="list-none">
          <RuleWarning text={t("web.admin.settings.requests.rules.undescribed", { plugin })} />
        </ul>
      ) : null}
      {types.length === 1 ? (
        panel(types[0]!)
      ) : (
        <Tabs value={tab} onValueChange={setChosen}>
          <TabsList
            aria-label={t("web.admin.settings.requests.routing.mediaType")}
            className="max-w-full flex-wrap justify-start group-data-[orientation=horizontal]/tabs:h-auto"
          >
            {types.map((type) => (
              <TabsTrigger key={type.media_type} value={type.media_type} className="px-4">
                {typeLabel(t, type)}
              </TabsTrigger>
            ))}
          </TabsList>
          {types.map((type) => (
            <TabsContent key={type.media_type} value={type.media_type}>
              {panel(type)}
            </TabsContent>
          ))}
        </Tabs>
      )}
    </div>
  );
}

type OpenDialog =
  | { kind: "pick" }
  | { kind: "add"; start?: { name: string; conditions: RequestRouteConditions } }
  | { kind: "edit"; id: string }
  | null;

/** What the rule list, its editor and its preview read about one type of title. */
export interface RulesOfTypeProps {
  type: RequestRuleMediaType;
  /** The name of the plugin that runs requests. */
  plugin: string;
  /** In the order they are checked. */
  rules: RequestRuleListing[];
  names: ReturnType<typeof useRuleLookups>["names"];
  lookups: ReturnType<ReturnType<typeof useRuleLookups>["lookupsFor"]>;
}

/** One type's rules in order. Every change saves right away. */
function RulesOfType({
  type,
  plugin,
  rules,
  names,
  lookups,
  system,
  fetching,
}: RulesOfTypeProps & {
  system: RequestSystemRef;
  /** The list is being read again; its order may be stale. */
  fetching: boolean;
}) {
  const t = useT();
  const mediaType = type.media_type;
  const [dialog, setDialog] = useState<OpenDialog>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [highlighted, setHighlighted] = useHighlightedRule();
  const toggle = useToggleRequestRule();
  const reorder = useReorderRequestRules(system);
  const remove = useDeleteRequestRule();
  const deleting = rules.find((rule) => rule.id === deletingId);
  const editor = {
    mediaType: type,
    plugin,
    lookups,
    names,
    onDone: (addedId?: string) => {
      setDialog(null);
      if (addedId) setHighlighted(addedId);
    },
  };

  return (
    <div className="py-2">
      {!type.requestable ? (
        <p className="text-muted-foreground py-2 text-sm">
          {t("web.admin.settings.requests.rules.notRequestable", { plugin })}
        </p>
      ) : null}
      {rules.length === 0 ? (
        <p className="text-muted-foreground py-2 text-sm">
          {t("web.admin.settings.requests.rules.empty", { media_type: mediaType })}
        </p>
      ) : (
        <RuleList
          label={
            isKnownType(mediaType)
              ? t("web.admin.settings.requests.list.rules", { media_type: mediaType })
              : t("web.admin.settings.requests.rules.otherType", { type: typeLabel(t, type) })
          }
          rules={rules}
          // Until the list is read again, its order is the one a change just replaced.
          busy={reorder.isPending || toggle.isPending || remove.isPending || fetching}
          highlighted={highlighted}
          details={(rule) => (
            <>
              <span className="text-foreground/80 block">
                {ruleSentence(rule.conditions, mediaType, names)}
              </span>
              {rule.summary ? (
                <span className="block wrap-anywhere">
                  {t("web.admin.settings.requests.list.sendsTo", {
                    destination: <span dir="auto">{rule.summary}</span>,
                  })}
                </span>
              ) : null}
            </>
          )}
          warnings={(rule) =>
            rule.problem ? <RuleWarning text={<span dir="auto">{rule.problem}</span>} /> : null
          }
          onReorder={(ids) => reorder.mutate({ mediaType, ids })}
          onEdit={type.requestable ? (rule) => setDialog({ kind: "edit", id: rule.id }) : undefined}
          onToggle={(rule, enabled) => toggle.mutate({ id: rule.id, enabled })}
          onDelete={(rule) => setDeletingId(rule.id)}
        />
      )}

      {type.requestable ? (
        <div className="pt-1 pb-2">
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => setDialog(isKnownType(mediaType) ? { kind: "pick" } : { kind: "add" })}
          >
            <Plus aria-hidden="true" />
            {t("web.admin.settings.requests.list.addRule")}
          </Button>
        </div>
      ) : null}

      <Dialog open={dialog !== null} onOpenChange={(open) => !open && setDialog(null)}>
        <DialogContent className="sm:max-w-2xl [&>*]:min-w-0">
          {dialog?.kind === "pick" && isKnownType(mediaType) ? (
            <PresetStep
              mediaType={mediaType}
              rules={rules}
              onPick={(start) => setDialog({ kind: "add", start })}
              onCancel={() => setDialog(null)}
            />
          ) : dialog?.kind === "add" ? (
            <NewRequestRule {...editor} start={dialog.start} />
          ) : dialog?.kind === "edit" ? (
            <EditRequestRule key={dialog.id} {...editor} id={dialog.id} />
          ) : null}
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={deleting !== undefined}
        onOpenChange={(open) => !open && setDeletingId(null)}
        title={t("web.admin.settings.requests.ruleEditor.deleteTitle", {
          rule: deleting?.name ?? "",
        })}
        description={t("web.admin.settings.requests.rules.deleteDescription")}
        confirmLabel={t("web.admin.settings.requests.shared.delete")}
        variant="destructive"
        onConfirm={() => deleting && remove.mutate(deleting.id)}
      />
    </div>
  );
}

/** The common rules to start from. */
function PresetStep({
  mediaType,
  rules,
  onPick,
  onCancel,
}: {
  mediaType: RequestRouteMediaType;
  rules: RequestRuleListing[];
  onPick: (start?: { name: string; conditions: RequestRouteConditions }) => void;
  onCancel: () => void;
}) {
  const language = adminLanguage(typeof navigator === "undefined" ? undefined : navigator.language);
  return (
    <RulePresetPicker
      presets={RULE_PRESET_IDS.map((id) => rulePreset(id, mediaType, language, false))}
      inUse={presetsInUse(rules, mediaType, language)}
      onPick={(preset) =>
        onPick(preset ? { name: preset.ruleName, conditions: preset.conditions } : undefined)
      }
      onCancel={onCancel}
    />
  );
}
