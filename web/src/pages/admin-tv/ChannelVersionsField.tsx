import { useId } from "react";
import { RadioGroup as RadioGroupPrimitive } from "radix-ui";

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
      {/* Side by side while three labels fit the panel, else one under the other. */}
      <RadioGroupPrimitive.Root
        aria-labelledby={id}
        aria-describedby={`${id}-help ${id}-refusal`}
        value={value}
        onValueChange={(next) => onChange(next as TvVersions)}
        className="bg-muted/50 grid gap-1 rounded-xl p-1 @md:w-fit @md:grid-cols-3"
      >
        {TV_VERSIONS.map((choice) => (
          <RadioGroupPrimitive.Item
            key={choice}
            value={choice}
            className="text-muted-foreground hover:text-foreground focus-visible:ring-ring/50 data-[state=checked]:bg-background data-[state=checked]:text-foreground min-h-11 rounded-lg px-3.5 py-1.5 text-[0.84375rem] font-medium outline-none focus-visible:ring-[3px] disabled:cursor-not-allowed disabled:opacity-45 @md:min-h-9"
          >
            {t(TEXT[choice].name)}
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
