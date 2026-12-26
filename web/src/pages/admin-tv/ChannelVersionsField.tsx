import { useId } from "react";
import { RadioGroup as RadioGroupPrimitive } from "radix-ui";

import { Button } from "@/components/ui/button";
import { useT, type MessageKey } from "@/i18n";

import { TV_VERSIONS, type TvVersions } from "./channelRule";
import { TvFieldError } from "./tvPresentation";

const TEXT: Record<TvVersions, { name: MessageKey; help: MessageKey }> = {
  any: { name: "web.admin.tv.builder.versions.any", help: "web.admin.tv.builder.versions.anyHelp" },
  skip_4k_only: {
    name: "web.admin.tv.builder.versions.skip4k",
    help: "web.admin.tv.builder.versions.skip4kHelp",
  },
  has_4k: {
    name: "web.admin.tv.builder.versions.has4k",
    help: "web.admin.tv.builder.versions.has4kHelp",
  },
};

/** Which movies and episodes play by the versions they have, and what the choice does. */
export function ChannelVersionsField({
  value,
  onChange,
  refusal,
}: {
  value: TvVersions;
  onChange: (next: TvVersions) => void;
  refusal?: string;
}) {
  const t = useT();
  const id = useId();
  return (
    <div className="@container grid gap-2">
      <h3 id={id} className="text-sm font-semibold">
        {t("web.admin.tv.builder.versions.title")}
      </h3>
      {/* Side by side where there is room, one under the other on a phone. */}
      <RadioGroupPrimitive.Root
        aria-labelledby={id}
        aria-describedby={`${id}-help ${id}-refusal`}
        value={value}
        onValueChange={(next) => onChange(next as TvVersions)}
        className="flex flex-col gap-2 @md:flex-row @md:flex-wrap"
      >
        {TV_VERSIONS.map((choice) => (
          <RadioGroupPrimitive.Item key={choice} value={choice} asChild>
            <Button
              size="sm"
              variant={value === choice ? "default" : "outline"}
              className="h-auto min-h-8 max-w-full py-1 whitespace-normal @max-md:min-h-11"
            >
              {t(TEXT[choice].name)}
            </Button>
          </RadioGroupPrimitive.Item>
        ))}
      </RadioGroupPrimitive.Root>
      <p id={`${id}-help`} aria-live="polite" className="text-muted-foreground text-[0.8125rem]">
        {t(TEXT[value].help)}
      </p>
      <TvFieldError id={`${id}-refusal`}>{refusal}</TvFieldError>
    </div>
  );
}
