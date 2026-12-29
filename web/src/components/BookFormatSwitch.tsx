import { RadioGroup } from "radix-ui";
import { BookOpen, Headphones, type LucideIcon } from "lucide-react";

import type { BookFormat } from "@/api/types";
import { useT, type MessageKey } from "@/i18n";
import { cn } from "@/lib/utils";

const OPTIONS: ReadonlyArray<{ value: BookFormat | "all"; label: MessageKey; icon?: LucideIcon }> =
  [
    { value: "all", label: "web.catalog.mediaType.all" },
    { value: "audiobook", label: "web.catalog.mediaType.audiobooks", icon: Headphones },
    { value: "ebook", label: "web.catalog.mediaType.ebooks", icon: BookOpen },
  ];

/** Shows the page of a library that holds both formats in one of them, or in both (undefined). */
export default function BookFormatSwitch({
  value,
  onChange,
  className,
}: {
  value: BookFormat | undefined;
  onChange: (format: BookFormat | undefined) => void;
  className?: string;
}) {
  const t = useT();
  return (
    <RadioGroup.Root
      value={value ?? "all"}
      onValueChange={(next) => onChange(next === "all" ? undefined : (next as BookFormat))}
      orientation="horizontal"
      aria-label={t("web.library.browse.formatLabel")}
      className={cn(
        "surface-panel max-w-full items-center gap-0.5 overflow-x-auto rounded-full p-1 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden",
        className,
      )}
    >
      {OPTIONS.map(({ value: option, label, icon: Icon }) => (
        <RadioGroup.Item
          key={option}
          value={option}
          className="text-muted-foreground hover:text-foreground data-[state=checked]:bg-primary data-[state=checked]:text-primary-foreground flex shrink-0 items-center gap-1.5 rounded-full px-3 py-1.5 text-sm font-medium transition-colors sm:px-4"
        >
          {Icon ? <Icon className="size-4 shrink-0" aria-hidden="true" /> : null}
          {t(label)}
        </RadioGroup.Item>
      ))}
    </RadioGroup.Root>
  );
}
