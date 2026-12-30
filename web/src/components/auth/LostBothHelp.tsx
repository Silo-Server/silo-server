import { useT } from "@/i18n";
import { SECOND_FACTOR_RESET_COMMAND } from "@/lib/secondFactor";

/** Who can help a person who has neither their app nor a recovery code. */
export function LostBothHelp() {
  const t = useT();
  return t("web.auth.secondFactor.lostBoth", {
    command: SECOND_FACTOR_RESET_COMMAND,
    code: (chunks) => <code className="wrap-anywhere">{chunks}</code>,
  });
}
