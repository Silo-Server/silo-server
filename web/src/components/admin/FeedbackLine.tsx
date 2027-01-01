import { isCanceledText } from "@/lib/secondFactor";
import { cn } from "@/lib/utils";

export type Feedback = { tone: "ok" | "error"; text: string } | null;

/**
 * What the last action did. A polite live region always exists so a success
 * is announced; an error is an alert. Either one takes focus, because it
 * replaces the control the admin used. Closing the code dialog is only a note.
 */
export function FeedbackLine({
  feedback,
  focusRef,
}: {
  feedback: Feedback;
  focusRef: React.RefObject<HTMLParagraphElement | null>;
}) {
  const canceled = feedback !== null && isCanceledText(feedback.text);
  const failed = feedback?.tone === "error" && !canceled;
  return (
    <div aria-live="polite">
      {feedback ? (
        <p
          ref={focusRef}
          tabIndex={-1}
          role={failed ? "alert" : undefined}
          className={cn(
            "py-1 text-sm focus:outline-none",
            failed
              ? "text-destructive"
              : canceled
                ? "text-muted-foreground"
                : "text-green-600 dark:text-green-400",
          )}
        >
          {feedback.text}
        </p>
      ) : null}
    </div>
  );
}
