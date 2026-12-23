import { useId, useState } from "react";
import type { FormEvent, ReactNode } from "react";

import type { AccessGroup } from "@/api/types";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useSetInviteCodeAccessGroup, type InviteCode } from "@/hooks/queries/admin/inviteCodes";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

import { TOUCH_FIELD_CLASS, TOUCH_SELECT_CLASS, TOUCH_SELECT_ITEM_CLASS } from "./touchClasses";

/** The select's value for no group of its own: the server's default group. */
const DEFAULT_VALUE = "default";

/** The access group list as the Invite codes tab has it. */
export interface InviteCodeGroups {
  /** Undefined until the list has loaded once. */
  list: AccessGroup[] | undefined;
  failed: boolean;
  retrying: boolean;
  retry: () => void;
}

function useDefaultGroupLabel(groups: InviteCodeGroups): string {
  const t = useT();
  const name = groups.list?.find((group) => group.is_default)?.name;
  return name
    ? t("web.admin.settings.invitations.create.defaultGroup", { name })
    : t("web.admin.settings.invitations.create.serverDefault");
}

/** The group a code's signups join. A group whose name isn't known never reads as the default. */
export function InviteCodeGroupName({
  groupId,
  groups,
}: {
  groupId: string | null | undefined;
  groups: InviteCodeGroups;
}) {
  const t = useT();
  const defaultLabel = useDefaultGroupLabel(groups);
  const group = groups.list?.find((candidate) => String(candidate.id) === groupId);
  if (group) {
    return (
      <span dir="auto" className="break-words">
        {group.name}
      </span>
    );
  }
  if (!groups.list && !groups.failed) {
    return <span className="text-muted-foreground">{t("common.loading")}</span>;
  }
  return (
    <span className="text-muted-foreground break-words">
      {groupId == null ? defaultLabel : t("web.admin.settings.inviteCodes.group.nameUnavailable")}
    </span>
  );
}

/** Picks an access group by id; null is the server's default group. */
export function InviteCodeGroupSelect({
  value,
  onChange,
  groups,
  hint,
  disabled = false,
}: {
  value: string | null;
  onChange: (value: string | null) => void;
  groups: InviteCodeGroups;
  hint?: string;
  disabled?: boolean;
}) {
  const t = useT();
  const id = useId();
  const defaultLabel = useDefaultGroupLabel(groups);
  const list = groups.list ?? [];
  // A code can name the default group outright, and then keeps it when another
  // group becomes the default, so that choice stays apart from "default".
  const options = list.filter((group) => !group.is_default || String(group.id) === value);
  const known = value === null || options.some((group) => String(group.id) === value);
  return (
    <div className="min-w-0 space-y-2">
      <Label htmlFor={id}>{t("web.admin.settings.invitations.create.accessGroup")}</Label>
      <Select
        value={groups.list || value !== null ? (value ?? DEFAULT_VALUE) : ""}
        onValueChange={(next) => onChange(next === DEFAULT_VALUE ? null : next)}
        disabled={disabled || (!groups.list && value === null)}
      >
        <SelectTrigger
          id={id}
          className={cn(
            "w-full min-w-0 *:data-[slot=select-value]:block *:data-[slot=select-value]:truncate",
            TOUCH_SELECT_CLASS,
          )}
          aria-describedby={hint ? `${id}-hint` : undefined}
        >
          <SelectValue placeholder={t("common.loading")} />
        </SelectTrigger>
        <SelectContent>
          <SelectItem value={DEFAULT_VALUE} className={TOUCH_SELECT_ITEM_CLASS}>
            {defaultLabel}
          </SelectItem>
          {options.map((group) => (
            <SelectItem key={group.id} value={String(group.id)} className={TOUCH_SELECT_ITEM_CLASS}>
              <span dir="auto">{group.name}</span>
            </SelectItem>
          ))}
          {!known && (
            <SelectItem value={value} className={TOUCH_SELECT_ITEM_CLASS}>
              {t("web.admin.settings.inviteCodes.group.nameUnavailable")}
            </SelectItem>
          )}
        </SelectContent>
      </Select>
      {hint && (
        <p id={`${id}-hint`} className="text-muted-foreground text-xs">
          {hint}
        </p>
      )}
    </div>
  );
}

/** Says the access groups could not be loaded, with a button that tries again. */
export function InviteCodeGroupsFailed({ groups }: { groups: InviteCodeGroups }) {
  const t = useT();
  return (
    <div role="alert" className="text-sm">
      {t("web.admin.access.groups.loadFailed", {
        reload: (chunks) => <RetryGroupsButton groups={groups}>{chunks}</RetryGroupsButton>,
      })}
    </div>
  );
}

export function RetryGroupsButton({
  groups,
  children,
}: {
  groups: InviteCodeGroups;
  children: ReactNode;
}) {
  return (
    <Button
      type="button"
      variant="outline"
      size="sm"
      className={TOUCH_FIELD_CLASS}
      disabled={groups.retrying}
      onClick={groups.retry}
    >
      {children}
    </Button>
  );
}

/** Changes the group later signups with a code join. */
export function ChangeInviteCodeGroupForm({
  code,
  groups,
  onBusy,
  onClose,
}: {
  code: InviteCode;
  groups: InviteCodeGroups;
  onBusy: (busy: boolean) => void;
  onClose: () => void;
}) {
  const t = useT();
  const [groupId, setGroupId] = useState(code.access_group_id ?? null);
  const change = useSetInviteCodeAccessGroup();

  function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (change.isPending) return;
    onBusy(true);
    change.mutate(
      { id: code.id, access_group_id: groupId },
      { onSuccess: onClose, onSettled: () => onBusy(false) },
    );
  }

  return (
    <form onSubmit={handleSubmit} className="min-w-0 space-y-4">
      {!groups.list && groups.failed ? (
        <InviteCodeGroupsFailed groups={groups} />
      ) : (
        <InviteCodeGroupSelect
          value={groupId}
          onChange={(next) => {
            setGroupId(next);
            change.reset();
          }}
          groups={groups}
          disabled={change.isPending}
        />
      )}
      {change.isError && (
        <p role="alert" className="text-destructive text-sm break-words">
          {change.error instanceof Error
            ? change.error.message
            : t("web.admin.settings.hooks.inviteCodes.updateFailed")}
        </p>
      )}
      <Button
        type="submit"
        className={cn("w-full", TOUCH_FIELD_CLASS)}
        disabled={change.isPending || !groups.list}
      >
        {change.isPending ? t("web.admin.access.groups.saving") : t("common.save")}
      </Button>
    </form>
  );
}
