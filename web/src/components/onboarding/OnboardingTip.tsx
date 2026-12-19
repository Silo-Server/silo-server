import type { ReactNode } from "react";
import { Lightbulb, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";

/** The inline look every onboarding tip shares; see useOnboardingTip. */
export function OnboardingTip({
  children,
  action,
  onDismiss,
}: {
  children: ReactNode;
  action?: ReactNode;
  onDismiss: () => void;
}) {
  const t = useT();
  return (
    <aside className="surface-panel flex items-start gap-3 rounded-2xl border-0 p-4">
      <Lightbulb className="text-primary mt-0.5 size-5 shrink-0" aria-hidden="true" />
      <div className="min-w-0 flex-1 space-y-3 text-sm">
        <p>{children}</p>
        {action}
      </div>
      <Button
        variant="ghost"
        size="icon"
        className="size-8 shrink-0"
        aria-label={t("web.onboarding.tips.dismiss")}
        onClick={onDismiss}
      >
        <X className="size-4" aria-hidden="true" />
      </Button>
    </aside>
  );
}
