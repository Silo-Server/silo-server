import { AuthCard } from "@/components/auth/AuthCard";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";

/**
 * After a sign-in with a recovery code: offers to set up an authenticator app
 * while that code still counts as the second step, so nobody needs another one.
 */
export function RecoveryCodeUsed({
  onSetUp,
  onLater,
}: {
  onSetUp: () => void;
  onLater: () => void;
}) {
  const t = useT();
  return (
    <AuthCard title={t("web.auth.secondFactor.usedRecovery.title")}>
      <div className="space-y-4">
        <p className="text-sm">{t("web.auth.secondFactor.usedRecovery.description")}</p>
        <p className="text-muted-foreground text-sm">
          {t("web.auth.secondFactor.usedRecovery.noCode")}
        </p>
        <div className="space-y-2">
          <Button
            type="button"
            className="h-auto min-h-9 w-full whitespace-normal"
            onClick={onSetUp}
          >
            {t("web.auth.secondFactor.usedRecovery.setUp")}
          </Button>
          <Button type="button" variant="ghost" className="w-full" onClick={onLater}>
            {t("web.auth.secondFactor.usedRecovery.later")}
          </Button>
        </div>
      </div>
    </AuthCard>
  );
}
