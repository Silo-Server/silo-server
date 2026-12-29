import { useId, useMemo, useRef, useState } from "react";
import { ArrowDown, ArrowUp, Plus, X } from "lucide-react";

import type { AccessGroup, PluginInstallation } from "@/api/types";
import { v2ErrorText } from "@/api/v2/request";
import { FeedbackLine, type Feedback } from "@/components/admin/FeedbackLine";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { useAccessGroups } from "@/hooks/queries/admin/accessGroups";
import {
  useAdoptGroupMappingAccounts,
  useGroupMapping,
  useGroupMappingAccounts,
  useSaveGroupMapping,
  type GroupMapping,
  type GroupMappingWrite,
} from "@/hooks/queries/admin/groupMapping";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { authProviderLabel } from "@/lib/externalSignInAdmin";

import { FieldGroup } from "./FieldGroup";
import { SETTINGS_CONTROL_WIDTH, SettingFieldRow, SettingFieldStatus } from "./SettingField";

interface RuleDraft {
  /** Stable React key for a row, never sent. */
  key: number;
  provider_group_id: string;
  provider_group_name: string;
  access_group_id: string;
}

interface Draft {
  enabled: boolean;
  fallback: string;
  source: string;
  rules: RuleDraft[];
}

let nextRuleKey = 1;

function draftOf(mapping: GroupMapping): Draft {
  return {
    enabled: mapping.state === "on",
    fallback: mapping.fallback_access_group_id ?? "",
    source: mapping.source,
    rules: mapping.rules.map((rule) => ({
      key: nextRuleKey++,
      provider_group_id: rule.provider_group_id,
      provider_group_name: rule.provider_group_name ?? "",
      access_group_id: rule.access_group_id,
    })),
  };
}

function sameDraft(a: Draft, b: Draft): boolean {
  return (
    a.enabled === b.enabled &&
    a.fallback === b.fallback &&
    a.source === b.source &&
    a.rules.length === b.rules.length &&
    a.rules.every(
      (rule, i) =>
        rule.provider_group_id === b.rules[i]?.provider_group_id &&
        rule.access_group_id === b.rules[i]?.access_group_id,
    )
  );
}

function groupName(id: string | null | undefined, groups: AccessGroup[]): string {
  return groups.find((group) => String(group.id) === id)?.name ?? "";
}

/**
 * Settings → Sign-in: access groups from the sign-in provider's groups. The
 * mapping saves on its own button, not the page's save bar: turning it off
 * moves accounts at once, and that waits for a confirmation. The rules are in
 * docs/architecture/external-sign-in.md ("Access groups from provider groups").
 */
export function ProviderGroupMappingSection({
  installation,
}: {
  installation: PluginInstallation;
}) {
  const t = useT();
  const name = authProviderLabel(installation);
  const query = useGroupMapping(installation.id);
  const groups = useAccessGroups().data ?? [];
  const save = useSaveGroupMapping(installation.id);
  const [edit, setEdit] = useState<Draft | null>(null);
  // The ETag of the read the draft started from, so a save never pairs an
  // old draft with a newer read's ETag.
  const [baseEtag, setBaseEtag] = useState<string | null>(null);
  const [feedback, setFeedback] = useState<Feedback>(null);
  const [confirmOff, setConfirmOff] = useState(false);
  const [adopting, setAdopting] = useState(false);
  const feedbackRef = useRef<HTMLParagraphElement>(null);
  const listId = useId();

  const mapping = query.data?.mapping;
  const saved = useMemo(() => (mapping ? draftOf(mapping) : null), [mapping]);
  const draft = edit ?? saved;

  if (query.isLoading) {
    return (
      <FieldGroup label={t("web.admin.settings.signIn.groupMapping.title")}>
        <Skeleton className="my-3 h-16 w-full" />
      </FieldGroup>
    );
  }
  if (!mapping || !draft || !saved || !query.data) {
    return query.isError ? (
      <FieldGroup label={t("web.admin.settings.signIn.groupMapping.title")}>
        <p className="text-muted-foreground py-3 text-sm" role="status">
          {t("web.admin.settings.signIn.groupMapping.loadFailed")}
        </p>
      </FieldGroup>
    ) : null;
  }

  const dirty = !sameDraft(draft, saved);
  const update = (patch: Partial<Draft>) => {
    setFeedback(null);
    if (!edit) setBaseEtag(query.data.etag);
    setEdit({ ...draft, ...patch });
  };
  const discard = () => {
    setEdit(null);
    setBaseEtag(null);
    setFeedback(null);
  };
  const updateRule = (index: number, patch: Partial<RuleDraft>) =>
    update({ rules: draft.rules.map((rule, i) => (i === index ? { ...rule, ...patch } : rule)) });
  const moveRule = (index: number, by: number) => {
    const rules = [...draft.rules];
    const [rule] = rules.splice(index, 1);
    if (!rule) return;
    rules.splice(index + by, 0, rule);
    update({ rules });
  };
  const seenName = (id: string) => mapping.seen_groups.find((group) => group.id === id)?.name ?? "";
  const sourceChanged =
    mapping.source !== "" &&
    mapping.current_source !== "" &&
    draft.source !== mapping.current_source;
  const incomplete =
    draft.fallback === "" ||
    draft.rules.some((rule) => rule.provider_group_id.trim() === "" || rule.access_group_id === "");
  const turningOff = mapping.state === "on" && !draft.enabled;
  // The server counts the accounts outside the saved fallback group. For another
  // one, or on an older server that leaves the count out, it isn't known.
  const movingAccounts =
    draft.fallback === mapping.fallback_access_group_id ? mapping.release_accounts : undefined;

  async function submit() {
    if (!draft || !query.data) return;
    setConfirmOff(false);
    const body: GroupMappingWrite = {
      enabled: draft.enabled,
      fallback_access_group_id: draft.fallback,
      // Rules written before any group was seen take the first source seen.
      source: draft.source === "" ? mapping!.current_source : draft.source,
      rules: draft.rules.map((rule) => {
        const id = rule.provider_group_id.trim();
        return {
          provider_group_id: id,
          provider_group_name: rule.provider_group_name || seenName(id),
          access_group_id: rule.access_group_id,
        };
      }),
    };
    try {
      await save.mutateAsync({ etag: baseEtag ?? query.data.etag, body });
      setEdit(null);
      setBaseEtag(null);
      setFeedback({ tone: "ok", text: t("web.admin.settings.signIn.groupMapping.saved") });
    } catch (error) {
      // Another save may have won; Discard then starts from the fresh read.
      void query.refetch();
      setFeedback({
        tone: "error",
        text: v2ErrorText(error, t("web.admin.settings.signIn.groupMapping.saveFailed")),
      });
      requestAnimationFrame(() => feedbackRef.current?.focus());
    }
  }

  return (
    <FieldGroup
      label={t("web.admin.settings.signIn.groupMapping.title")}
      description={t("web.admin.settings.signIn.groupMapping.description", { name })}
      dirty={dirty}
    >
      {!mapping.supported ? (
        <p className="text-muted-foreground py-3 text-sm" role="status">
          {t("web.admin.settings.signIn.groupMapping.unsupported", { name })}
        </p>
      ) : (
        <>
          <SettingFieldRow
            label={t("web.admin.settings.signIn.groupMapping.enabledLabel")}
            description={t("web.admin.settings.signIn.groupMapping.enabledDescription", { name })}
            dirty={draft.enabled !== saved.enabled}
            status={
              !mapping.provider_active && !draft.enabled ? (
                <SettingFieldStatus tone="muted">
                  {t("web.admin.settings.signIn.groupMapping.providerOff", { name })}
                </SettingFieldStatus>
              ) : mapping.state === "releasing" ? (
                <SettingFieldStatus tone="warn">
                  {t("web.admin.settings.signIn.groupMapping.releasing")}
                </SettingFieldStatus>
              ) : null
            }
          >
            <Switch
              checked={draft.enabled}
              disabled={
                (!mapping.provider_active && !draft.enabled) || mapping.state === "releasing"
              }
              onCheckedChange={(enabled) => update({ enabled })}
              aria-label={t("web.admin.settings.signIn.groupMapping.enabledLabel")}
            />
          </SettingFieldRow>

          <SettingFieldRow
            label={t("web.admin.settings.signIn.groupMapping.fallbackLabel")}
            description={t("web.admin.settings.signIn.groupMapping.fallbackDescription")}
            dirty={draft.fallback !== saved.fallback}
          >
            <Select value={draft.fallback} onValueChange={(fallback) => update({ fallback })}>
              <SelectTrigger
                className={SETTINGS_CONTROL_WIDTH}
                aria-label={t("web.admin.settings.signIn.groupMapping.fallbackLabel")}
              >
                <SelectValue
                  placeholder={t("web.admin.settings.signIn.groupMapping.chooseGroup")}
                />
              </SelectTrigger>
              <SelectContent>
                {groups.map((group) => (
                  <SelectItem key={group.id} value={String(group.id)}>
                    {group.name}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </SettingFieldRow>

          {sourceChanged ? (
            <div className="border-border/60 flex flex-col gap-2 border-b py-3.5 sm:flex-row sm:items-center sm:justify-between">
              <p className="text-sm text-amber-600 dark:text-amber-400" role="status">
                {t("web.admin.settings.signIn.groupMapping.sourceChanged", { name })}
              </p>
              <Button
                variant="outline"
                size="sm"
                onClick={() => update({ source: mapping.current_source })}
              >
                {t("web.admin.settings.signIn.groupMapping.useNewSource")}
              </Button>
            </div>
          ) : null}

          <div className="border-border/60 border-b py-3.5">
            <p className="text-sm font-medium">
              {t("web.admin.settings.signIn.groupMapping.rulesLabel")}
            </p>
            <p className="text-muted-foreground mt-1 text-xs">
              {t("web.admin.settings.signIn.groupMapping.rulesDescription")}
            </p>
            <datalist id={listId}>
              {mapping.seen_groups.map((group) => (
                <option key={group.id} value={group.id}>
                  {t("web.admin.settings.signIn.groupMapping.seenGroupOption", {
                    name: group.name || group.id,
                    count: group.accounts,
                  })}
                </option>
              ))}
            </datalist>
            <ol className="mt-3 space-y-2">
              {draft.rules.map((rule, index) => (
                <li key={rule.key} className="flex flex-col gap-2 sm:flex-row sm:items-center">
                  <span className="text-muted-foreground w-6 text-xs tabular-nums">
                    {index + 1}
                  </span>
                  <Input
                    className="sm:flex-1"
                    list={listId}
                    value={rule.provider_group_id}
                    placeholder={t(
                      "web.admin.settings.signIn.groupMapping.providerGroupPlaceholder",
                    )}
                    aria-label={t("web.admin.settings.signIn.groupMapping.providerGroupLabel", {
                      position: index + 1,
                    })}
                    onChange={(event) =>
                      updateRule(index, {
                        provider_group_id: event.target.value,
                        provider_group_name: "",
                      })
                    }
                  />
                  <Select
                    value={rule.access_group_id}
                    onValueChange={(access_group_id) => updateRule(index, { access_group_id })}
                  >
                    <SelectTrigger
                      className="sm:w-48"
                      aria-label={t("web.admin.settings.signIn.groupMapping.ruleGroupLabel", {
                        position: index + 1,
                      })}
                    >
                      <SelectValue
                        placeholder={t("web.admin.settings.signIn.groupMapping.chooseGroup")}
                      />
                    </SelectTrigger>
                    <SelectContent>
                      {groups.map((group) => (
                        <SelectItem key={group.id} value={String(group.id)}>
                          {group.name}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <div className="flex gap-1">
                    <Button
                      variant="ghost"
                      size="icon"
                      disabled={index === 0}
                      onClick={() => moveRule(index, -1)}
                      aria-label={t("web.admin.settings.signIn.groupMapping.moveUp", {
                        position: index + 1,
                      })}
                    >
                      <ArrowUp className="h-4 w-4" aria-hidden="true" />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      disabled={index === draft.rules.length - 1}
                      onClick={() => moveRule(index, 1)}
                      aria-label={t("web.admin.settings.signIn.groupMapping.moveDown", {
                        position: index + 1,
                      })}
                    >
                      <ArrowDown className="h-4 w-4" aria-hidden="true" />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      onClick={() => update({ rules: draft.rules.filter((_, i) => i !== index) })}
                      aria-label={t("web.admin.settings.signIn.groupMapping.removeRule", {
                        position: index + 1,
                      })}
                    >
                      <X className="h-4 w-4" aria-hidden="true" />
                    </Button>
                  </div>
                </li>
              ))}
            </ol>
            {draft.rules.length === 0 ? (
              <p className="text-muted-foreground mt-2 text-xs">
                {t("web.admin.settings.signIn.groupMapping.noRules")}
              </p>
            ) : null}
            <Button
              variant="outline"
              size="sm"
              className="mt-3"
              onClick={() =>
                update({
                  rules: [
                    ...draft.rules,
                    {
                      key: nextRuleKey++,
                      provider_group_id: "",
                      provider_group_name: "",
                      access_group_id: "",
                    },
                  ],
                })
              }
            >
              <Plus className="h-4 w-4" aria-hidden="true" />
              {t("web.admin.settings.signIn.groupMapping.addRule")}
            </Button>
          </div>

          <SettingFieldRow
            label={t("web.admin.settings.signIn.groupMapping.accountsLabel")}
            description={t("web.admin.settings.signIn.groupMapping.accountsManaged", {
              count: mapping.managed_accounts,
            })}
            status={
              <SettingFieldStatus tone="muted">
                {t("web.admin.settings.signIn.groupMapping.accountsPinned", {
                  count: mapping.pinned_accounts,
                })}
              </SettingFieldStatus>
            }
          >
            <Button
              variant="outline"
              size="sm"
              disabled={mapping.pinned_accounts === 0}
              onClick={() => setAdopting(true)}
            >
              {t("web.admin.settings.signIn.groupMapping.chooseAccounts")}
            </Button>
          </SettingFieldRow>

          <div className="flex flex-wrap items-center gap-3 py-3.5">
            <Button
              disabled={!dirty || incomplete || save.isPending}
              onClick={() => (turningOff ? setConfirmOff(true) : void submit())}
            >
              {t("common.save")}
            </Button>
            <Button variant="ghost" disabled={!dirty || save.isPending} onClick={discard}>
              {t("web.admin.settings.signIn.groupMapping.discard")}
            </Button>
            <FeedbackLine feedback={feedback} focusRef={feedbackRef} />
          </div>

          <ConfirmDialog
            open={confirmOff}
            onOpenChange={setConfirmOff}
            title={t("web.admin.settings.signIn.groupMapping.offConfirmTitle")}
            description={
              movingAccounts === undefined
                ? t("web.admin.settings.signIn.provider.binding.impactUnknown")
                : t("web.admin.settings.signIn.groupMapping.offConfirmDescription", {
                    count: movingAccounts,
                    group: groupName(draft.fallback, groups),
                  })
            }
            confirmLabel={t("web.admin.settings.signIn.groupMapping.offConfirmAction")}
            variant="destructive"
            isPending={save.isPending}
            onConfirm={() => void submit()}
          />
          {adopting ? (
            <AdoptAccountsDialog
              installationId={installation.id}
              groups={groups}
              onClose={() => setAdopting(false)}
            />
          ) : null}
        </>
      )}
    </FieldGroup>
  );
}

/** Pick linked accounts an administrator keeps and hand them to the rules. Nothing starts selected. */
function AdoptAccountsDialog({
  installationId,
  groups,
  onClose,
}: {
  installationId: number;
  groups: AccessGroup[];
  onClose: () => void;
}) {
  const t = useT();
  const accounts = useGroupMappingAccounts(installationId, true, true);
  const adopt = useAdoptGroupMappingAccounts(installationId);
  const [chosen, setChosen] = useState<Set<string>>(new Set());
  const [error, setError] = useState<string | null>(null);
  const items = accounts.data?.pages.flatMap((page) => page.items) ?? [];

  function providerGroupsText(account: (typeof items)[number]): string {
    if (account.groups === null) return t("web.admin.settings.signIn.groupMapping.noGroupsYet");
    if (account.groups.length === 0) return t("web.admin.settings.signIn.groupMapping.inNoGroups");
    return joinList(account.groups.map((group) => group.name || group.id));
  }

  async function confirm() {
    setError(null);
    try {
      await adopt.mutateAsync([...chosen].map(Number));
      onClose();
    } catch (err) {
      setError(v2ErrorText(err, t("web.admin.settings.signIn.groupMapping.adoptFailed")));
    }
  }

  return (
    <Dialog open onOpenChange={(open) => (!open ? onClose() : undefined)}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{t("web.admin.settings.signIn.groupMapping.adoptTitle")}</DialogTitle>
          <DialogDescription>
            {t("web.admin.settings.signIn.groupMapping.adoptDescription")}
          </DialogDescription>
        </DialogHeader>
        {accounts.isLoading ? <Skeleton className="h-24 w-full" /> : null}
        {accounts.isSuccess && items.length === 0 ? (
          <p className="text-muted-foreground text-sm">
            {t("web.admin.settings.signIn.groupMapping.adoptNone")}
          </p>
        ) : null}
        <ul className="divide-border/60 divide-y">
          {items.map((account) => (
            <li key={account.id} className="flex items-start gap-3 py-2.5">
              <Checkbox
                id={`adopt-${account.id}`}
                checked={chosen.has(account.id)}
                onCheckedChange={(on) => {
                  const next = new Set(chosen);
                  if (on === true) next.add(account.id);
                  else next.delete(account.id);
                  setChosen(next);
                }}
              />
              <label htmlFor={`adopt-${account.id}`} className="min-w-0 flex-1 text-sm">
                <span className="font-medium">{account.username}</span>
                <span className="text-muted-foreground block text-xs">
                  {t("web.admin.settings.signIn.groupMapping.adoptAccountLine", {
                    current:
                      groupName(account.access_group_id, groups) ||
                      t("web.admin.settings.signIn.groupMapping.noAccessGroup"),
                    expected:
                      groupName(account.expected_access_group_id, groups) ||
                      t("web.admin.settings.signIn.groupMapping.unchanged"),
                  })}
                </span>
                <span className="text-muted-foreground block truncate text-xs">
                  {providerGroupsText(account)}
                </span>
              </label>
            </li>
          ))}
        </ul>
        {accounts.hasNextPage ? (
          <Button
            variant="ghost"
            size="sm"
            disabled={accounts.isFetchingNextPage}
            onClick={() => void accounts.fetchNextPage()}
          >
            {t("web.admin.settings.signIn.groupMapping.loadMore")}
          </Button>
        ) : null}
        {error ? (
          <p className="text-destructive text-sm" role="alert">
            {error}
          </p>
        ) : null}
        <DialogFooter>
          <Button variant="ghost" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button disabled={chosen.size === 0 || adopt.isPending} onClick={() => void confirm()}>
            {t("web.admin.settings.signIn.groupMapping.adoptAction", { count: chosen.size })}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
