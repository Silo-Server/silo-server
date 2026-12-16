import { ChevronRight } from "lucide-react";
import { lazy, Suspense, useState } from "react";

import type { PolicyVendorModule } from "@/api/adminPolicy";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion";
import { usePolicyVendor } from "@/hooks/queries/admin/policy";
import { useT } from "@/i18n";

import { policyDomainMeta } from "./policyPresentation";
import { groupVendorModules, parseRankLadder, type LadderTier } from "./vendorBaseline";

// Loads CodeMirror only when an admin expands a baseline module's Rego source.
const RegoEditor = lazy(() =>
  import("@/components/policy/RegoEditor").then((module) => ({ default: module.RegoEditor })),
);

const DOMAIN_ORDER = ["scope", "permission", "action"] as const;

function ModuleSourceAccordion({ module }: { module: PolicyVendorModule }) {
  const t = useT();
  const [open, setOpen] = useState(false);
  return (
    <Accordion
      type="single"
      collapsible
      value={open ? "source" : ""}
      onValueChange={(value) => setOpen(value === "source")}
    >
      <AccordionItem value="source" className="border-0">
        <AccordionTrigger className="text-muted-foreground py-2 text-xs font-medium hover:no-underline [&>svg]:hidden">
          <span className="inline-flex items-center gap-1">
            <ChevronRight aria-hidden className="size-3.5 transition-transform" />
            {t("web.admin.access.policy.baseline.viewSource")}
            <span className="font-mono font-normal">
              {t("web.admin.access.policy.baseline.modulePath", { path: module.path })}
            </span>
          </span>
        </AccordionTrigger>
        <AccordionContent>
          {open && (
            <Suspense
              fallback={
                <p className="text-muted-foreground text-sm">
                  {t("web.admin.access.policy.editor.loading")}
                </p>
              }
            >
              <RegoEditor value={module.source} readOnly height="320px" />
            </Suspense>
          )}
        </AccordionContent>
      </AccordionItem>
    </Accordion>
  );
}

function Ladder({ tiers, caption }: { tiers: LadderTier[]; caption: string }) {
  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center gap-1.5" role="list" aria-label={caption}>
        {tiers.map((tier, index) => (
          <div key={tier.rank} className="flex items-center gap-1.5" role="listitem">
            {index > 0 && (
              <ChevronRight aria-hidden className="text-muted-foreground/50 size-3.5" />
            )}
            <span className="bg-secondary text-foreground/85 rounded-md px-2 py-1 font-mono text-xs">
              {tier.labels.join(" · ")}
            </span>
          </div>
        ))}
      </div>
      <p className="text-muted-foreground text-xs">{caption}</p>
    </div>
  );
}

interface LadderCardProps {
  title: string;
  caption: string;
  module: PolicyVendorModule;
}

function LadderCard({ title, caption, module }: LadderCardProps) {
  const t = useT();
  const tiers = parseRankLadder(module.source);
  return (
    <section className="surface-panel-subtle rounded-2xl p-5">
      <h3 className="text-sm font-semibold">{title}</h3>
      <div className="mt-3">
        {tiers ? (
          <Ladder tiers={tiers} caption={caption} />
        ) : (
          <p className="text-muted-foreground text-xs">
            {t("web.admin.access.policy.baseline.tiersUnparsed")}
          </p>
        )}
      </div>
      <div className="mt-2">
        <ModuleSourceAccordion module={module} />
      </div>
    </section>
  );
}

export function PolicyVendorViewer() {
  const t = useT();
  const { data: modules, isLoading, error } = usePolicyVendor();

  if (isLoading) {
    return (
      <p className="text-muted-foreground text-sm">
        {t("web.admin.access.policy.baseline.loading")}
      </p>
    );
  }

  if (error) {
    return (
      <div className="border-destructive/40 bg-destructive/10 text-destructive-label rounded-lg border px-3 py-2 text-sm">
        {t("web.admin.access.policy.baseline.loadFailed")}
      </div>
    );
  }

  if (!modules?.length) {
    return (
      <div className="surface-panel-subtle text-muted-foreground rounded-2xl p-6 text-sm">
        {t("web.admin.access.policy.baseline.empty")}
      </div>
    );
  }

  const grouped = groupVendorModules(modules);

  return (
    <div className="space-y-5">
      <p className="text-muted-foreground max-w-prose text-sm">
        {t("web.admin.access.policy.baseline.intro")}
      </p>

      {DOMAIN_ORDER.map((domain) => {
        const module = grouped.domains.get(domain);
        if (!module) return null;
        const meta = policyDomainMeta(domain, t);
        return (
          <section key={domain} className="surface-panel rounded-2xl border-0 p-5">
            <div className="flex items-start gap-3">
              <div className="bg-secondary text-secondary-foreground rounded-xl p-2.5">
                <meta.icon aria-hidden className="size-5" />
              </div>
              <div className="min-w-0">
                <h2 className="text-base font-semibold tracking-tight">{meta.title}</h2>
                <ul className="text-foreground/85 mt-3 space-y-2 text-sm">
                  {meta.baseline.map((rule) => (
                    <li key={rule} className="flex gap-2.5">
                      <span
                        aria-hidden
                        className="bg-muted-foreground/40 mt-[7px] size-1.5 shrink-0 rounded-full"
                      />
                      <span>{rule}</span>
                    </li>
                  ))}
                </ul>
                {meta.overrideCan && (
                  <p className="text-muted-foreground border-border mt-4 border-s-2 ps-3 text-xs leading-relaxed">
                    {meta.overrideCan}
                  </p>
                )}
                <div className="mt-3">
                  <ModuleSourceAccordion module={module} />
                </div>
              </div>
            </div>
          </section>
        );
      })}

      <div className="grid gap-5 lg:grid-cols-2">
        {grouped.ratings && (
          <LadderCard
            title={t("web.admin.access.policy.baseline.ratingTiers")}
            caption={t("web.admin.access.policy.baseline.ratingCaption")}
            module={grouped.ratings}
          />
        )}
        {grouped.quality && (
          <LadderCard
            title={t("web.admin.access.policy.baseline.qualityTiers")}
            caption={t("web.admin.access.policy.baseline.qualityCaption")}
            module={grouped.quality}
          />
        )}
      </div>

      {grouped.other.map((module) => (
        <section key={module.path} className="surface-panel-subtle rounded-2xl p-5">
          <h3 className="font-mono text-sm font-semibold">{module.path}</h3>
          <div className="mt-3">
            <Suspense
              fallback={
                <p className="text-muted-foreground text-sm">
                  {t("web.admin.access.policy.editor.loading")}
                </p>
              }
            >
              <RegoEditor value={module.source} readOnly height="320px" />
            </Suspense>
          </div>
        </section>
      ))}
    </div>
  );
}
