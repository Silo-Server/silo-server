import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import {
  Select,
  SelectTrigger,
  SelectValue,
  SelectContent,
  SelectItem,
} from "@/components/ui/select";
import type { RequestIntegration, RequestProfilePolicy } from "@/api/types";
import type { RequestIntegrationDescription, RequestRouting } from "@/api/v2/adminRequests";
import { useT } from "@/i18n";
import { profileKey } from "./requestServerModel";

type Catalog = NonNullable<RequestIntegrationDescription["profile_catalogs"]>[number];
type Policies = NonNullable<RequestIntegration["profile_policies"]>;

export function ProfileChoices({
  label,
  catalog,
  policy,
  rule,
  onChange,
}: {
  label: string;
  catalog: Catalog;
  policy?: RequestProfilePolicy;
  rule?: boolean;
  onChange: (value?: RequestProfilePolicy) => void;
}) {
  const t = useT();
  const profiles = catalog.profiles ?? [];
  const allowed = policy?.allowed ?? [];
  const current = policy?.default;
  const stale =
    policy &&
    (policy.source !== catalog.source ||
      allowed.some((id) => !profiles.some((p) => p.value === id)));
  function select(ids: string[], preferred?: string) {
    const value = preferred && ids.includes(preferred) ? preferred : ids.length === 1 ? ids[0] : "";
    onChange({ allowed: ids, default: value, source: catalog.source });
  }
  return (
    <div className="bg-card min-w-0 overflow-hidden rounded-lg border">
      <div className="flex flex-wrap items-center justify-between gap-2 p-3 text-sm font-medium">
        <span className="min-w-0 wrap-anywhere">{label}</span>
        <Select
          value={policy ? "selected" : "all"}
          onValueChange={(value) => {
            if (value === "all") onChange();
            else
              select(
                profiles.map((p) => p.value),
                catalog.default,
              );
          }}
        >
          <SelectTrigger
            aria-label={label}
            size="sm"
            className="max-w-full min-w-0 text-xs font-normal"
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all">
              {rule
                ? t("web.admin.requests.profiles.inherit")
                : t("web.admin.requests.profiles.all")}
            </SelectItem>
            <SelectItem value="selected" disabled={!profiles.length}>
              {t("web.admin.requests.profiles.selected")}
            </SelectItem>
          </SelectContent>
        </Select>
      </div>
      {stale ? (
        <p role="alert" className="text-warning-label border-t p-3 text-sm">
          {t("web.admin.requests.profiles.stale")}
        </p>
      ) : policy ? (
        <>
          <div className="bg-muted/40 text-muted-foreground flex justify-between border-y px-3 py-1.5 text-xs">
            <span>{t("web.admin.requests.profiles.allowed")}</span>
            <span>{t("web.admin.requests.profiles.default")}</span>
          </div>
          <RadioGroup
            aria-label={label}
            value={current ?? ""}
            onValueChange={(value) => select(allowed, value)}
            className="max-h-64 gap-0 divide-y overflow-y-auto"
          >
            {profiles.map(({ value, label }) => {
              const enabled = allowed.includes(value);
              return (
                <div key={value} className="flex min-h-10 items-center justify-between gap-2 px-3">
                  <label className="flex min-w-0 flex-1 items-center gap-2 py-2 text-sm wrap-anywhere">
                    <Checkbox
                      checked={enabled}
                      disabled={enabled && allowed.length === 1}
                      onCheckedChange={() =>
                        select(
                          enabled ? allowed.filter((id) => id !== value) : [...allowed, value],
                          current,
                        )
                      }
                    />
                    {label}
                  </label>
                  <RadioGroupItem
                    value={value}
                    className="grid size-10 shrink-0 place-items-center disabled:opacity-30"
                    disabled={!enabled}
                    aria-label={t("web.admin.requests.profiles.defaultLabel", { profile: label })}
                  />
                </div>
              );
            })}
          </RadioGroup>
          {!current ? (
            <p role="alert" className="text-warning-label border-t p-3 text-xs">
              {t("web.admin.requests.profiles.choose")}
            </p>
          ) : null}
        </>
      ) : null}
    </div>
  );
}

export function ServerProfiles({
  description,
  routing,
  policies,
  onChange,
}: {
  description: RequestIntegrationDescription;
  routing?: Pick<RequestRouting, "plan_movies" | "plan_series">;
  policies?: Policies;
  onChange: (value: Policies) => void;
}) {
  const t = useT();
  const catalogs = (description.profile_catalogs ?? []).filter(({ media_type }) =>
    media_type === "movie" ? routing?.plan_movies : media_type === "series" && routing?.plan_series,
  );
  if (!catalogs.length && !Object.keys(policies ?? {}).length) return null;
  function destinationLabel(catalog: Catalog) {
    const media =
      catalog.media_type === "movie"
        ? t("web.admin.settings.requests.routing.movies")
        : t("web.admin.settings.requests.routing.series");
    const variant =
      description.variants.find((v) => v.id === catalog.variant_id)?.label || catalog.variant_id;
    return [media, variant].join(" · ");
  }
  function change(key: string, value?: RequestProfilePolicy) {
    const next = { ...policies };
    if (value) next[key] = value;
    else delete next[key];
    onChange(next);
  }
  return (
    <section className="space-y-2 border-t pt-4">
      <h3 className="text-sm font-semibold">{t("web.admin.requests.profiles.title")}</h3>
      <p className="text-muted-foreground text-sm">{t("web.admin.requests.profiles.hint")}</p>
      {catalogs.map((catalog) => {
        const key = profileKey(catalog);
        return (
          <ProfileChoices
            key={key}
            label={destinationLabel(catalog)}
            catalog={catalog}
            policy={policies?.[key]}
            onChange={(value) => change(key, value)}
          />
        );
      })}
      {Object.keys(policies ?? {})
        .filter((key) => !catalogs.some((catalog) => profileKey(catalog) === key))
        .map((key) => {
          const paused =
            routing && description.profile_catalogs?.find((catalog) => profileKey(catalog) === key);
          return (
            <div key={key} className="flex flex-wrap items-center justify-between gap-2 text-sm">
              {paused ? (
                <div>
                  <span className="font-medium">{destinationLabel(paused)}</span>
                  <p className="text-muted-foreground text-xs">
                    {t("web.admin.requests.profiles.paused")}
                  </p>
                </div>
              ) : (
                <span>{t("web.admin.requests.profiles.offline", { destination: key })}</span>
              )}
              <Button
                type="button"
                variant="link"
                size="sm"
                className="px-0"
                onClick={() => change(key)}
              >
                {t("web.admin.requests.profiles.clear")}
              </Button>
            </div>
          );
        })}
    </section>
  );
}
