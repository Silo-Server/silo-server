import { useId } from "react";

/** One card of an account's Sign-in tab. */
export function SignInPanel({
  title,
  headingRef,
  actions,
  children,
}: {
  title: string;
  headingRef?: React.RefObject<HTMLHeadingElement | null>;
  actions?: React.ReactNode;
  children: React.ReactNode;
}) {
  const headingId = useId();
  return (
    <section
      aria-labelledby={headingId}
      className="surface-panel overflow-hidden rounded-2xl border-0"
    >
      <div className="border-border flex flex-wrap items-center justify-between gap-2 border-b px-4 py-3">
        <h3
          id={headingId}
          ref={headingRef}
          tabIndex={headingRef ? -1 : undefined}
          className="text-sm font-medium focus:outline-none"
        >
          {title}
        </h3>
        {actions}
      </div>
      <div className="space-y-3 px-4 py-3">{children}</div>
    </section>
  );
}
