import { Fragment } from "react";
import type { TVProgram } from "@/api/v2/tv";
import { useAppLanguage, useT, type MessageKey } from "@/i18n";
import { joinList } from "@/lib/appLocale";

type Credit = NonNullable<TVProgram["credits"]>[number];

const ROLE_LABELS: Record<Credit["role"], MessageKey> = {
  director: "web.tv.credit.director",
  actor: "web.tv.credit.actor",
  writer: "web.tv.credit.writer",
  adapter: "web.tv.credit.adapter",
  producer: "web.tv.credit.producer",
  composer: "web.tv.credit.composer",
  editor: "web.tv.credit.editor",
  presenter: "web.tv.credit.presenter",
  commentator: "web.tv.credit.commentator",
  guest: "web.tv.credit.guest",
};

/**
 * The people a live channel's guide credits on a programme, closed until
 * asked for: each role once, in the order the guide first names it, with its
 * names in the guide's order. A programme with no credits shows nothing.
 */
export function ProgramCredits({ credits }: { credits: readonly Credit[] | undefined }) {
  const t = useT();
  // The names are joined in the interface language's own way.
  useAppLanguage();
  if (!credits?.length) return null;
  const byRole = new Map<Credit["role"], string[]>();
  for (const { role, name } of credits) {
    const names = byRole.get(role);
    if (names) names.push(name);
    else byRole.set(role, [name]);
  }
  return (
    <details data-testid="program-credits" className="text-sm">
      <summary className="text-muted-foreground cursor-pointer text-xs font-semibold select-none">
        {t("web.tv.detail.credits")}
      </summary>
      <dl className="mt-2 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
        {[...byRole].map(([role, names]) => (
          <Fragment key={role}>
            <dt className="text-muted-foreground">{t(ROLE_LABELS[role])}</dt>
            <dd dir="auto" className="min-w-0 [overflow-wrap:anywhere]">
              {joinList(names)}
            </dd>
          </Fragment>
        ))}
      </dl>
    </details>
  );
}
