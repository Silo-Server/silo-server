import { isCanceledText } from "@/lib/secondFactor";
import { cn } from "@/lib/utils";

/** Why an action didn't happen. When the person closed the code dialog, it is a neutral note. */
export function ActionError({
  id,
  className,
  children: text,
}: {
  id?: string;
  className?: string;
  children: string;
}) {
  const canceled = isCanceledText(text);
  return (
    <p
      id={id}
      role={canceled ? "status" : "alert"}
      className={cn("text-sm", canceled ? "text-muted-foreground" : "text-destructive", className)}
    >
      {text}
    </p>
  );
}
