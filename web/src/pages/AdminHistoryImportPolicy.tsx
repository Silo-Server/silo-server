import { useId, useState, type ReactNode } from "react";
import { toast } from "sonner";
import { isAdminImportConflict, type AdminImportPolicy } from "@/api/v2/adminHistoryImports";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import { Switch } from "@/components/ui/switch";
import {
  useAdminHistoryImportPolicy,
  useUpdateAdminHistoryImportPolicy,
} from "@/hooks/queries/admin/history-import-sources";
import { useT, type MessageKey } from "@/i18n";

type PersonalImports = AdminImportPolicy["personal_imports"];

const MODES: { value: PersonalImports; label: MessageKey; hint: MessageKey }[] = [
  {
    value: "off",
    label: "web.admin.historyImport.policy.mode.off",
    hint: "web.admin.historyImport.policy.mode.offHint",
  },
  {
    value: "admin_sources",
    label: "web.admin.historyImport.policy.mode.adminSources",
    hint: "web.admin.historyImport.policy.mode.adminSourcesHint",
  },
  {
    value: "own_servers",
    label: "web.admin.historyImport.policy.mode.ownServers",
    hint: "web.admin.historyImport.policy.mode.ownServersHint",
  },
];

/** The anchor other admin pages link to for this card. */
export const PERSONAL_IMPORTS_ANCHOR = "personal-imports";

type Draft = { mode: PersonalImports; blocked: string[] };

function sameKeys(a: string[], b: string[]) {
  const left = [...a].sort();
  const right = [...b].sort();
  return left.length === right.length && left.every((key, i) => key === right[i]);
}

/**
 * What people may import watch history from on their own: Plex, Emby and
 * Jellyfin servers, and each installed watch provider. The server enforces
 * it; imports the admin runs on this page are not affected.
 */
export function PersonalImportPolicyCard({
  conflictNotice,
}: {
  /** Renders the shared stale-edit notice with a reload action. */
  conflictNotice: (onReload: () => Promise<void>) => ReactNode;
}) {
  const t = useT();
  const titleId = useId();
  const policy = useAdminHistoryImportPolicy(true);
  const update = useUpdateAdminHistoryImportPolicy();
  const [draft, setDraft] = useState<Draft | null>(null);
  const [conflict, setConflict] = useState(false);

  if (policy.isLoading) return null;
  const current = policy.data;
  const mode = draft?.mode ?? current?.personal_imports ?? "own_servers";
  // Blocked keys for providers that are not installed stay as they are.
  const blocked = draft?.blocked ?? current?.blocked_watch_providers ?? [];
  const dirty =
    current !== undefined &&
    draft !== null &&
    (draft.mode !== current.personal_imports ||
      !sameKeys(draft.blocked, current.blocked_watch_providers));

  function setProviderAllowed(key: string, allowed: boolean) {
    const next = blocked.filter((item) => item !== key);
    if (!allowed) next.push(key);
    setDraft({ mode, blocked: next });
  }

  function save() {
    if (!current) return;
    update.mutate(
      { body: { personal_imports: mode, blocked_watch_providers: blocked }, etag: current.etag },
      {
        onSuccess: () => {
          setDraft(null);
          setConflict(false);
          toast.success(t("web.admin.historyImport.policy.saved"));
        },
        onError: (error) => {
          if (isAdminImportConflict(error)) {
            setConflict(true);
            return;
          }
          toast.error(
            error instanceof Error && error.message
              ? error.message
              : t("web.admin.historyImport.policy.saveFailed"),
          );
        },
      },
    );
  }

  return (
    <section
      id={PERSONAL_IMPORTS_ANCHOR}
      aria-labelledby={titleId}
      className="max-w-3xl space-y-4 rounded-xl border p-4"
    >
      <div className="space-y-1">
        <h2 id={titleId} className="text-sm font-semibold tracking-wide">
          {t("web.admin.historyImport.policy.title")}
        </h2>
        <p className="text-muted-foreground text-sm">
          {t("web.admin.historyImport.policy.description")}
        </p>
      </div>
      {!current ? (
        <p role="alert" className="text-destructive text-sm">
          {t("web.admin.historyImport.policy.loadFailed")}
        </p>
      ) : (
        <>
          <RadioGroup
            value={mode}
            onValueChange={(value) => setDraft({ mode: value as PersonalImports, blocked })}
            aria-label={t("web.admin.historyImport.policy.mode.label")}
            className="gap-3"
          >
            {MODES.map((option) => (
              <ModeOption key={option.value} {...option} />
            ))}
          </RadioGroup>

          <div className="space-y-2 border-t pt-4">
            <h3 className="text-sm font-medium">
              {t("web.admin.historyImport.policy.providers.title")}
            </h3>
            <p className="text-muted-foreground text-sm">
              {t("web.admin.historyImport.policy.providers.description")}
            </p>
            {current.watch_providers.length === 0 ? (
              <p className="text-muted-foreground text-sm">
                {t("web.admin.historyImport.policy.providers.none")}
              </p>
            ) : (
              <ul className="space-y-2">
                {current.watch_providers.map((provider) => (
                  <ProviderSwitch
                    key={provider.key}
                    name={provider.display_name}
                    allowed={!blocked.includes(provider.key)}
                    onChange={(allowed) => setProviderAllowed(provider.key, allowed)}
                  />
                ))}
              </ul>
            )}
          </div>

          {conflict
            ? conflictNotice(async () => {
                await policy.refetch();
                setConflict(false);
              })
            : null}
          <Button type="button" size="sm" disabled={!dirty || update.isPending} onClick={save}>
            {t("web.admin.historyImport.policy.save")}
          </Button>
        </>
      )}
    </section>
  );
}

function ModeOption({ value, label, hint }: (typeof MODES)[number]) {
  const t = useT();
  const id = useId();
  const hintId = useId();
  return (
    <div className="flex items-start gap-3">
      <RadioGroupItem id={id} value={value} aria-describedby={hintId} className="mt-px" />
      <div className="min-w-0">
        <Label htmlFor={id} className="text-sm font-medium">
          {t(label)}
        </Label>
        <p id={hintId} className="text-muted-foreground mt-0.5 text-[0.8125rem]">
          {t(hint)}
        </p>
      </div>
    </div>
  );
}

function ProviderSwitch({
  name,
  allowed,
  onChange,
}: {
  name: string;
  allowed: boolean;
  onChange: (allowed: boolean) => void;
}) {
  const id = useId();
  return (
    <li className="flex items-center justify-between gap-4">
      <Label htmlFor={id} className="text-sm">
        {name}
      </Label>
      <Switch id={id} checked={allowed} onCheckedChange={onChange} />
    </li>
  );
}
