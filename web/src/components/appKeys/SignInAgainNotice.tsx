import { useT } from "@/i18n";

// The browser's login flow cannot renew in place. Keep a working session
// until the viewer explicitly signs out, even if a provider cancels.
export function SignInAgainNotice({ signInAgain }: { signInAgain: boolean }) {
  const t = useT();
  return (
    <p role="status" className="text-muted-foreground text-sm">
      {signInAgain
        ? t("web.settings.signInAgain.manageDevices")
        : t("web.settings.signInAgain.useApp")}
    </p>
  );
}
