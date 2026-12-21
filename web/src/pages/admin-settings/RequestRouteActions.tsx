import { useId, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { ArrowDown, ArrowUp, Plus, Trash2 } from "lucide-react";
import { requestDescriptionQuery } from "@/hooks/queries/admin/requests";
import { isLegacyArr, isLegacySeerr, isLegacyProfileKey } from "@/lib/adminRequestRouterLegacy";
import { useT } from "@/i18n";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { ProfileChoices } from "./RequestProfilePolicy";
import { DestinationOverrides } from "./RequestRouteFields";
import type { RoutingScope } from "./RequestRuleEditor";
import { actionVersion, type RouteActions } from "./requestRoutingModel";
import { RequestRouteDestinationSummary } from "./RequestRouteDestinationSummary";
import {
  profileKey,
  serverInstallation,
  resultsOnly,
  supportsResultSelection,
} from "./requestServerModel";

type Action = RouteActions[number];

const noServer = "__none__";
const legacySlots = ["standard", "uhd"];

export function ActionSummary({ actions, scope }: { actions: RouteActions; scope: RoutingScope }) {
  return actions.map((action) => <ActionLine key={action.slot} action={action} scope={scope} />);
}

// A route list can refer to the same connection in many rules. Share one
// probe with the editor, and keep the saved variant ID if it is offline.
function useDescription(
  server: RoutingScope["servers"][number] | undefined,
  mediaType: RoutingScope["mediaType"],
) {
  return useQuery(requestDescriptionQuery(server, mediaType));
}

function supportsResults(scope: RoutingScope, id: string | undefined) {
  const server = scope.allServers.find((s) => s.id === id);
  return server && supportsResultSelection(server, scope.installations);
}

function ActionLine({ action, scope }: { action: Action; scope: RoutingScope }) {
  const t = useT();
  const server = scope.allServers.find((s) => s.id === action.integration_id);
  const probe = useDescription(
    scope.planning && server?.enabled && !action.skip ? server : undefined,
    scope.mediaType,
  );
  if (action.skip) {
    return (
      <span className="text-muted-foreground block text-xs wrap-anywhere">
        {[action.slot, t("web.admin.settings.requests.preview.outcomeNotSent")].join(" · ")}
      </span>
    );
  }
  const label = probe.data?.variants.find((v) => v.id === action.variant_id)?.label;
  const version = actionVersion(action, label);
  return (
    <RequestRouteDestinationSummary
      server={server}
      scope={scope}
      version={
        action.required
          ? version
          : [
              version,
              action.explicit_only
                ? t("web.requests.versions.onDemand")
                : t("web.admin.requests.queue.optional"),
            ].join(" · ")
      }
    />
  );
}

function ActionDestination({
  action,
  onChange,
  scope,
  index,
}: {
  action: Action;
  onChange: (action: Action) => void;
  scope: RoutingScope;
  index: number;
}) {
  const t = useT();
  const serverId = useId();
  const versionId = useId();
  const servers = scope.servers.filter(
    (s) =>
      s.enabled &&
      serverInstallation(scope.installations, s.installation_id, s.capability_id)?.capability
        .request_router?.fulfillment_revision === 1,
  );
  const selected = servers.find((server) => server.id === action.integration_id);
  const probe = useDescription(selected, scope.mediaType);
  const variants = probe.data?.variants ?? [];
  const catalog = probe.data?.profile_catalogs?.find(
    (c) => c.media_type === scope.mediaType && c.variant_id === action.variant_id,
  );
  const serverPolicy = catalog && selected?.profile_policies?.[profileKey(catalog)];
  const rule = action.profile_policy?.allowed ? action.profile_policy : undefined;
  const variant = variants.find((item) => item.id === action.variant_id);
  const negotiated = supportsResults(scope, selected?.id) || !!variant?.result_ref;
  const selectable = negotiated ? variant?.requestable === true : legacySlots.includes(action.slot);
  const legacySeerr = !negotiated && isLegacySeerr(selected);
  const alternate =
    legacySeerr && Object.keys(action.overrides ?? {}).some((key) => key.endsWith("_server_id"));
  const profileKeyName = probe.data?.route_controls?.find(
    (field) =>
      field.role === "profile" ||
      (!field.role &&
        !negotiated &&
        (legacySeerr || isLegacyArr(selected)) &&
        isLegacyProfileKey(field.key)),
  )?.key;
  const preset = profileKeyName && action.overrides?.[profileKeyName];
  const profiles =
    catalog && !alternate && (!serverPolicy || serverPolicy.source === catalog.source)
      ? {
          ...catalog,
          profiles: (catalog.profiles ?? []).filter(
            (p) => !serverPolicy || serverPolicy.allowed?.includes(p.value),
          ),
          default: preset != null ? String(preset) : (serverPolicy?.default ?? catalog.default),
        }
      : undefined;
  const controls = probe.data?.route_controls?.flatMap((field) => {
    // Profile IDs are meaningful only on the server that supplied them.
    // Keep an old override visible until the admin can clear it.
    if (legacySeerr && (serverPolicy || rule) && !alternate && field.key.endsWith("_server_id"))
      return [];
    if (field.key !== profileKeyName) return [field];
    if (rule && !preset) return [];
    if (!profiles) return [field];
    return [
      {
        ...field,
        control: "SELECT",
        dynamic_options: profiles.profiles.length > 0,
        options: profiles.profiles,
      },
    ];
  });
  return (
    <>
      <div className="grid gap-3 sm:grid-cols-2">
        <div className="grid min-w-0 gap-1 text-xs">
          <label htmlFor={serverId}>{t("web.admin.requests.detail.column.server")}</label>
          <Select
            value={action.integration_id || noServer}
            onValueChange={(value) =>
              onChange({
                ...action,
                integration_id: value === noServer ? "" : value,
                variant_id: "",
                explicit_only: undefined,
                profile_policy: undefined,
                overrides: {},
              })
            }
          >
            <SelectTrigger wrapValue id={serverId} className="w-full min-w-0">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={noServer}>
                {t("web.admin.settings.requests.shared.chooseServer")}
              </SelectItem>
              {!selected && action.integration_id ? (
                <SelectItem value={action.integration_id} disabled>
                  {scope.allServers.find((s) => s.id === action.integration_id)?.name ||
                    action.integration_id}
                </SelectItem>
              ) : null}
              {servers.map((s) => (
                <SelectItem key={s.id} value={s.id}>
                  {s.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <div className="grid min-w-0 gap-1 text-xs">
          <label htmlFor={versionId}>{t("web.player.quality.version")}</label>
          <Select
            value={action.variant_id ?? ""}
            disabled={!selected || !probe.data}
            onValueChange={(value) =>
              onChange({
                ...action,
                variant_id: value,
                slot: action.slot || (negotiated ? value : ""),
                explicit_only:
                  negotiated && !variants.find((item) => item.id === value)?.requestable
                    ? undefined
                    : action.explicit_only,
                overrides: {},
                profile_policy: undefined,
              })
            }
          >
            <SelectTrigger wrapValue id={versionId} className="w-full min-w-0">
              <SelectValue
                placeholder={
                  selected && probe.isPending
                    ? t("web.admin.settings.requests.destination.optionsLoading")
                    : t("web.player.quality.version")
                }
              />
            </SelectTrigger>
            <SelectContent>
              {action.variant_id && !variants.some((v) => v.id === action.variant_id) ? (
                <SelectItem disabled value={action.variant_id}>
                  {action.variant_id}
                </SelectItem>
              ) : null}
              {variants.map((v) => (
                <SelectItem key={v.id} value={v.id}>
                  {v.label || v.id}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      </div>
      {scope.versionsSupported && !action.required && (selectable || action.explicit_only) ? (
        <label className="flex items-center gap-2 text-sm">
          <Checkbox
            checked={action.explicit_only === true}
            onCheckedChange={(checked) => onChange({ ...action, explicit_only: checked === true })}
          />
          {t("web.requests.versions.onDemand")}
        </label>
      ) : null}
      {probe.isError ? (
        <p role="alert" className="text-destructive text-xs">
          {t("web.admin.settings.requests.destination.optionsFailed", {
            server: selected?.name ?? "",
            error: probe.error.message,
          })}
        </p>
      ) : null}
      {selected && probe.data && action.variant_id ? (
        <DestinationOverrides
          sectionId={String(index)}
          server={selected}
          profileDefault={
            profiles && profileKeyName
              ? { key: profileKeyName, value: serverPolicy?.default ?? catalog?.default }
              : undefined
          }
          installations={scope.installations}
          allowedFields={probe.data.route_fields}
          routeControls={controls ?? (negotiated ? [] : undefined)}
          overrides={action.overrides ?? {}}
          onChange={(overrides) => onChange({ ...action, overrides })}
          errors={{}}
          errorPrefix={"actions." + index}
        />
      ) : null}
      {profiles?.profiles.length ? (
        <ProfileChoices
          rule
          label={t("web.admin.requests.profiles.title")}
          catalog={profiles}
          policy={rule}
          onChange={(value) => {
            const overrides = { ...action.overrides };
            if (value && profileKeyName) delete overrides[profileKeyName];
            onChange({ ...action, overrides, profile_policy: value ?? {} });
          }}
        />
      ) : rule || (alternate && catalog) ? (
        <div className="text-muted-foreground space-y-2 text-sm">
          <p>
            {alternate
              ? t("web.admin.requests.profiles.alternate")
              : t("web.admin.requests.profiles.unavailable")}
          </p>
          {rule ? (
            <Button
              type="button"
              variant="link"
              size="sm"
              className="px-0"
              onClick={() => onChange({ ...action, profile_policy: {} })}
            >
              {t("web.admin.requests.profiles.clear")}
            </Button>
          ) : null}
        </div>
      ) : null}
    </>
  );
}

export function RequestRouteActions({
  actions,
  hasLegacyDestinations = false,
  scope,
  onChange,
  children,
}: {
  actions: RouteActions | undefined;
  hasLegacyDestinations?: boolean;
  scope: RoutingScope;
  onChange: (actions: RouteActions) => void;
  children: ReactNode;
}) {
  const t = useT();
  const listId = useId();
  const list = actions ?? [];
  if (!scope.planning && !list.length) return children;
  const hasResults = resultsOnly(scope.servers, scope.installations);
  const slots = Array.from(
    new Set([
      ...(hasResults ? [] : legacySlots),
      ...[...scope.rules, scope.fallback].flatMap(
        (route) => route?.actions?.map((a) => a.slot) ?? [],
      ),
    ]),
  );
  function add() {
    // New providers name their results. A slot can still be shared across
    // rules by choosing it from the existing names.
    const slot = hasResults ? "" : (slots.find((name) => !list.some((a) => a.slot === name)) ?? "");
    onChange([...list, { slot, required: true, skip: false }]);
  }
  function move(index: number, offset: number) {
    const next = [...list];
    const [a] = next.splice(index, 1);
    next.splice(index + offset, 0, a!);
    onChange(next);
  }
  return (
    <div className="space-y-3">
      {!list.length && (!hasResults || hasLegacyDestinations) ? children : null}
      <datalist id={listId}>
        {slots.map((name) => (
          <option key={name} value={name} />
        ))}
      </datalist>
      {list.map((action, index) => {
        const update = (a: Action) => onChange(list.map((item, i) => (index === i ? a : item)));
        return (
          <fieldset
            key={index}
            disabled={!scope.planning}
            className="border-border bg-muted/20 min-w-0 space-y-3 rounded-lg border p-3"
          >
            <div className="flex flex-wrap items-end justify-end gap-1">
              <label className="grid min-w-0 flex-1 gap-1 text-xs max-sm:basis-full">
                {t("web.admin.settings.requests.ruleEditor.name")}
                {action.explicit_only &&
                !supportsResults(scope, action.integration_id) &&
                legacySlots.includes(action.slot) ? (
                  <Select value={action.slot} onValueChange={(slot) => update({ ...action, slot })}>
                    <SelectTrigger
                      aria-label={t("web.admin.settings.requests.ruleEditor.name")}
                      className="w-full min-w-0"
                    >
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {legacySlots.map((slot) => (
                        <SelectItem key={slot} value={slot}>
                          {slot}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                ) : (
                  <Input
                    list={listId}
                    maxLength={100}
                    value={action.slot}
                    onChange={(event) => update({ ...action, slot: event.target.value })}
                  />
                )}
              </label>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t("web.admin.settings.requests.list.moveUp")}
                disabled={!index}
                onClick={() => move(index, -1)}
              >
                <ArrowUp />
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t("web.admin.settings.requests.list.moveDown")}
                disabled={index === list.length - 1}
                onClick={() => move(index, 1)}
              >
                <ArrowDown />
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={t("web.admin.settings.ai.providers.remove")}
                onClick={() => onChange(list.filter((_, i) => index !== i))}
              >
                <Trash2 />
              </Button>
            </div>
            <div className="flex flex-wrap gap-4 text-sm">
              <label className="flex items-center gap-2">
                <Checkbox
                  checked={action.skip}
                  onCheckedChange={(checked) =>
                    update({
                      slot: action.slot,
                      skip: checked === true,
                      required: checked !== true,
                    })
                  }
                />
                {t("web.settings.webhooks.setup.events.skip")}
              </label>
              {!action.skip ? (
                <label className="flex items-center gap-2">
                  <Checkbox
                    checked={action.required}
                    onCheckedChange={(checked) =>
                      update({
                        ...action,
                        required: checked === true,
                        explicit_only: undefined,
                      })
                    }
                  />
                  {t("web.admin.plugins.settings.required")}
                </label>
              ) : null}
            </div>
            {!action.skip ? (
              <ActionDestination action={action} index={index} scope={scope} onChange={update} />
            ) : null}
          </fieldset>
        );
      })}
      <Button
        type="button"
        variant="outline"
        size="sm"
        onClick={add}
        disabled={!scope.planning || list.length >= 64}
      >
        <Plus />
        {t("web.admin.requests.queue.column.actions")}
      </Button>
    </div>
  );
}
