import { useId } from "react";

import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useT } from "@/i18n";

import type { useNewCollection } from "./useNewCollection";

/** The name of a new collection and who sees it. */
export function NewCollectionFields({
  draft,
  disabled = false,
}: {
  draft: ReturnType<typeof useNewCollection>;
  disabled?: boolean;
}) {
  const t = useT();
  const errorId = useId();
  const visibilityId = useId();
  const { nameId, error } = draft;
  const choices = [
    {
      value: true,
      label: t("web.admin.tv.collections.create.visibility.everyone"),
      help: t("web.admin.tv.collections.create.visibility.everyoneHelp"),
    },
    {
      value: false,
      label: t("web.admin.tv.collections.create.visibility.grantedOnly"),
      help: t("web.admin.tv.collections.create.visibility.grantedOnlyHelp"),
    },
  ];
  return (
    <>
      <div className="space-y-1.5">
        <Label htmlFor={nameId}>{t("web.admin.tv.collections.field.name")}</Label>
        <Input
          id={nameId}
          value={draft.name}
          maxLength={200}
          required
          autoFocus
          disabled={disabled}
          aria-invalid={error ? true : undefined}
          aria-describedby={error ? errorId : undefined}
          onChange={(event) => {
            draft.setError("");
            draft.setName(event.target.value);
          }}
        />
      </div>
      {error ? (
        <p id={errorId} role="alert" className="text-destructive text-sm">
          {error}
        </p>
      ) : null}
      <fieldset className="space-y-2" disabled={disabled}>
        <legend className="text-sm font-medium">
          {t("web.admin.tv.collections.create.visibility.legend")}
        </legend>
        {choices.map((choice, index) => (
          <label key={String(choice.value)} className="flex items-start gap-2.5 text-sm">
            <input
              type="radio"
              name={visibilityId}
              className="accent-primary mt-0.5 size-4 shrink-0"
              checked={draft.everyone === choice.value}
              // Named by its label alone; the sentence under it is its description.
              aria-labelledby={`${visibilityId}-${index}-label`}
              aria-describedby={`${visibilityId}-${index}`}
              onChange={() => draft.setEveryone(choice.value)}
            />
            <span className="min-w-0">
              <span id={`${visibilityId}-${index}-label`} className="font-medium">
                {choice.label}
              </span>
              <span id={`${visibilityId}-${index}`} className="text-muted-foreground block text-xs">
                {choice.help}
              </span>
            </span>
          </label>
        ))}
      </fieldset>
    </>
  );
}
