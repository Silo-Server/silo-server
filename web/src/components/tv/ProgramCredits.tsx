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
 * The people the guide or the library credits on a program, closed until
 * asked for: each role once, in the order it is first named, with its names
 * in the order given. Actors with characters get a line each. A role this
 * build does not know is left out, and a program with no credits shows nothing.
 */
export function ProgramCredits({ credits }: { credits: readonly Credit[] | undefined }) {
  const t = useT();
  // The names are joined in the interface language's own way.
  useAppLanguage();
  const byRole = new Map<Credit["role"], Credit[]>();
  for (const credit of credits ?? []) {
    if (!Object.hasOwn(ROLE_LABELS, credit.role)) continue;
    const people = byRole.get(credit.role);
    if (people) people.push(credit);
    else byRole.set(credit.role, [credit]);
  }
  if (byRole.size === 0) return null;
  return (
    <details data-testid="program-credits" className="text-sm">
      <summary className="text-muted-foreground cursor-pointer text-xs font-semibold select-none">
        {t("web.tv.detail.credits")}
      </summary>
      <dl className="mt-2 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1">
        {[...byRole].map(([role, people]) => (
          <Fragment key={role}>
            <dt className="text-muted-foreground">{t(ROLE_LABELS[role])}</dt>
            <dd dir="auto" className="min-w-0 [overflow-wrap:anywhere]">
              {people.some(({ character }) => character) ? (
                <ul className="list-none space-y-0.5">
                  {people.map(({ name, character }, index) => (
                    <li key={index} dir="auto">
                      <bdi>{name}</bdi>
                      {character ? (
                        <>
                          {" "}
                          <bdi className="text-muted-foreground ms-1.5">{character}</bdi>
                        </>
                      ) : null}
                    </li>
                  ))}
                </ul>
              ) : (
                joinList(people.map(({ name }) => name))
              )}
            </dd>
          </Fragment>
        ))}
      </dl>
    </details>
  );
}
