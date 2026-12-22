import { useAuth } from "@/hooks/useAuth";
import { useBranding } from "@/hooks/useBranding";
import { useT } from "@/i18n";

export function AccountOnServer({ account, server }: { account: string; server: string }) {
  const t = useT();
  return (
    <span className="block text-sm font-medium wrap-anywhere">
      {t("web.auth.appCode.accountOnServer", {
        account: <bdi>{account}</bdi>,
        server: <bdi>{server}</bdi>,
      })}
    </span>
  );
}

export function CurrentAccountOnServer() {
  const { user } = useAuth();
  const { serverName, loaded } = useBranding();
  return user ? (
    <AccountOnServer account={user.username} server={loaded ? serverName : window.location.host} />
  ) : null;
}
