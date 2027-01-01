import { useRef, useState } from "react";
import { Link } from "react-router";
import { ShieldOff } from "lucide-react";

import type { AdminUser } from "@/api/types";
import { SignInPanel } from "@/components/admin/SignInPanel";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { Button } from "@/components/ui/button";
import { useResetAdminUserSecondFactor } from "@/hooks/queries/admin/secondFactor";
import { useAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";
import { adminSignInErrorText } from "@/lib/externalSignInAdmin";
import { TOUCH_HIT_AREA, TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

/**
 * Whether an account uses two-step sign-in, and the reset for a person who
 * lost their phone and recovery codes. An admin's own account is changed in
 * its settings, where the server asks for the password and a code.
 */
export function AdminUserTwoStep({
  user,
  manageable,
  onDone,
}: {
  user: AdminUser;
  /** The viewer may change this account (the Owner rule for admins). */
  manageable: boolean;
  onDone: (text: string) => void;
}) {
  const t = useT();
  const enrolled = user.second_factor_enrolled;
  const own = useAuth().user?.id === user.id;
  const reset = useResetAdminUserSecondFactor();
  const [open, setOpen] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // What to say once the dialog is gone.
  const outcome = useRef<string | null>(null);
  const name = { username: user.username };

  function confirm(event: React.MouseEvent) {
    // Stays open for the outcome: the request may first ask for a code.
    event.preventDefault();
    setError(null);
    reset.mutate(user.id, {
      onSuccess: ({ delivery_status }) => {
        outcome.current = t(
          delivery_status === "sent"
            ? "web.admin.common.adminUserSignIn.twoStep.resetDone"
            : "web.admin.common.adminUserSignIn.twoStep.resetDoneNoEmail",
          name,
        );
        setOpen(false);
      },
      onError: (failure) =>
        setError(
          adminSignInErrorText(failure, t("web.admin.common.adminUserSignIn.twoStep.resetFailed")),
        ),
    });
  }

  return (
    <SignInPanel title={t("web.admin.common.adminUserSignIn.twoStep.title")}>
      <p className="text-sm">
        {t(
          enrolled
            ? "web.admin.common.adminUserSignIn.twoStep.on"
            : "web.admin.common.adminUserSignIn.twoStep.off",
          name,
        )}
      </p>
      {own ? (
        <p className="text-muted-foreground text-xs">
          {t("web.admin.common.adminUserSignIn.twoStep.own", {
            link: (chunks) => (
              <Link
                to="/settings/account"
                className={cn("text-foreground underline", TOUCH_HIT_AREA)}
              >
                {chunks}
              </Link>
            ),
          })}
        </p>
      ) : !enrolled ? null : manageable ? (
        <>
          <p className="text-muted-foreground text-xs">
            {t("web.admin.common.adminUserSignIn.twoStep.resetHint")}
          </p>
          <Button
            type="button"
            size="sm"
            variant="outline"
            className="h-auto min-h-8 whitespace-normal"
            onClick={() => {
              setError(null);
              setOpen(true);
            }}
          >
            <ShieldOff aria-hidden="true" />
            {t("web.admin.common.adminUserSignIn.twoStep.reset")}
          </Button>
        </>
      ) : (
        <p className="text-muted-foreground text-xs">
          {t(
            user.is_owner
              ? "web.admin.common.adminUserSignIn.twoStep.ownerAccount"
              : "web.admin.common.adminUserSignIn.twoStep.ownerOnly",
          )}
        </p>
      )}
      <ConfirmDialog
        open={open}
        onOpenChange={(next) => {
          if (!reset.isPending) setOpen(next);
        }}
        title={t("web.admin.common.adminUserSignIn.twoStep.resetTitle", name)}
        description={t("web.admin.common.adminUserSignIn.twoStep.resetDescription", name)}
        confirmLabel={t("web.admin.common.adminUserSignIn.twoStep.reset")}
        className={TOUCH_TARGETS}
        variant="destructive"
        onConfirm={confirm}
        onCloseAutoFocus={(event) => {
          const text = outcome.current;
          if (!text) return;
          // The reset button is gone. The outcome takes focus, which the open dialog would take back.
          outcome.current = null;
          event.preventDefault();
          onDone(text);
        }}
        isPending={reset.isPending}
        error={error}
      />
    </SignInPanel>
  );
}
