import { useEffect, useRef, type FormEvent, type ReactNode } from "react";

import wordmark from "@/assets/setup/silo-wordmark.svg";
import { SiloBrand } from "@/components/SiloBrand";
import { AuthLanguagePicker } from "@/components/auth/AuthLanguagePicker";
import { Button } from "@/components/ui/button";
import { useT, type MessageKey } from "@/i18n";

import { useSetupScene, type SetupScene, type SetupStep } from "./setupScene";

const STEPS: { id: SetupStep; label: MessageKey }[] = [
  { id: "account", label: "web.setup.progress.account" },
  { id: "media", label: "web.setup.progress.media" },
  { id: "playback", label: "web.setup.progress.playback" },
  { id: "choices", label: "web.setup.progress.choices" },
  { id: "backups", label: "web.setup.progress.backups" },
  { id: "ai", label: "web.setup.progress.ai" },
];

/** The page every setup screen sits on: brand, progress, one column. */
export function SetupPage({
  step,
  words,
  progress,
  children,
}: Omit<SetupScene, "step"> & {
  /** The current step; left out on the last screen, which is past them all. */
  step?: SetupStep;
  children: ReactNode;
}) {
  const t = useT();
  const scene = step ?? "ready";
  useSetupScene({ step: scene, words, progress });
  const current = STEPS.findIndex((entry) => entry.id === step);
  return (
    <div className="setup-page" data-step={scene}>
      <header className="setup-top">
        <SiloBrand className="setup-brand" silo={wordmark} />
        {step ? (
          <ol className="setup-progress" aria-label={t("web.setup.progress.label")}>
            {STEPS.map((entry, index) => (
              <li
                key={entry.id}
                data-step={entry.id}
                data-state={index < current ? "done" : index === current ? "current" : "next"}
                aria-current={index === current ? "step" : undefined}
              >
                {t(entry.label)}
              </li>
            ))}
          </ol>
        ) : null}
        <AuthLanguagePicker className="setup-picker" />
      </header>
      <main key={scene} className="setup-main">
        {children}
      </main>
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
    <div role="status" className="setup-loading">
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

/** News that comes by itself, such as a restart, so it brings itself into view. */
export function SetupNews({
  tone,
  title,
  body,
  children,
}: {
  tone?: "warn";
  title?: string;
  body: string;
  children?: ReactNode;
}) {
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    box.current?.scrollIntoView({ block: "nearest" });
  }, [title, body]);
  return (
    <div
      ref={box}
      className="setup-notice"
      data-tone={tone}
      role={tone === "warn" ? "alert" : "status"}
    >
      {title ? <h2>{title}</h2> : null}
      <p>{body}</p>
      {children}
    </div>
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
        // React passes on a submit from a dialog opened inside this form too.
        if (event.target !== event.currentTarget) return;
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
