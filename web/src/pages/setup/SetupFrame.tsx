import type { FormEvent, ReactNode } from "react";
import { Check } from "lucide-react";

import { SiloBrand } from "@/components/SiloBrand";
import { AuthLanguagePicker } from "@/components/auth/AuthLanguagePicker";
import { Button } from "@/components/ui/button";
import { useT, type MessageKey } from "@/i18n";
import "@/styles/setup.css";

export type SetupStep = "account" | "media" | "choices";

const STEPS: { id: SetupStep; label: MessageKey }[] = [
  { id: "account", label: "web.setup.progress.account" },
  { id: "media", label: "web.setup.progress.media" },
  { id: "choices", label: "web.setup.progress.choices" },
];

/** The page every setup screen sits on: brand, progress, one column. */
export function SetupPage({
  step,
  wide = false,
  children,
}: {
  /** The current step; left out on the last screen, which is past them all. */
  step?: SetupStep;
  wide?: boolean;
  children: ReactNode;
}) {
  const t = useT();
  const current = STEPS.findIndex((entry) => entry.id === step);
  return (
    <div className="setup-page" data-step={step}>
      <AuthLanguagePicker />
      <div className="setup-column" data-wide={wide || undefined}>
        <header className="setup-top">
          <SiloBrand variant="mark" className="size-8" />
          {step ? (
            <ol className="setup-progress" aria-label={t("web.setup.progress.label")}>
              {STEPS.map((entry, index) => (
                <li
                  key={entry.id}
                  data-state={index < current ? "done" : index === current ? "current" : "next"}
                  aria-current={index === current ? "step" : undefined}
                >
                  {index < current ? <Check className="size-3.5" aria-hidden="true" /> : null}
                  {t(entry.label)}
                </li>
              ))}
            </ol>
          ) : null}
        </header>
        <main key={step ?? "ready"} className="setup-main">
          {children}
        </main>
      </div>
    </div>
  );
}

export function SetupHeading({ title, lede }: { title: string; lede?: ReactNode }) {
  return (
    <div className="setup-heading">
      <h1>{title}</h1>
      {lede ? <p>{lede}</p> : null}
    </div>
  );
}

export function SetupLoading() {
  const t = useT();
  return (
    <div role="status" className="text-muted-foreground p-8 text-sm">
      {t("web.ui.loading")}
    </div>
  );
}

/** A screen that only explains a problem and offers to try again. */
export function SetupProblem({
  step,
  title,
  body,
  onRetry,
}: {
  /** Left out past the last step. */
  step?: SetupStep;
  title: string;
  body?: string;
  onRetry: () => void;
}) {
  const t = useT();
  return (
    <SetupPage step={step}>
      <SetupHeading title={title} lede={body} />
      <div className="setup-actions">
        <Button type="button" size="lg" onClick={onRetry}>
          {t("common.tryAgain")}
        </Button>
      </div>
    </SetupPage>
  );
}

/**
 * A screen's form. The fields lock while it saves, so an edit made after the
 * button was pressed can't miss the request; a Radix select opens on
 * pointerdown even in a disabled fieldset, so pointer input is cut off too.
 */
export function SetupForm({
  busy,
  onSubmit,
  actions,
  children,
}: {
  busy: boolean;
  onSubmit: () => void;
  actions: ReactNode;
  children: ReactNode;
}) {
  return (
    <form
      noValidate
      className="setup-form"
      onSubmit={(event: FormEvent) => {
        event.preventDefault();
        if (!busy) onSubmit();
      }}
    >
      <fieldset disabled={busy} className={busy ? "pointer-events-none contents" : "contents"}>
        {children}
      </fieldset>
      <div className="setup-actions">{actions}</div>
    </form>
  );
}
