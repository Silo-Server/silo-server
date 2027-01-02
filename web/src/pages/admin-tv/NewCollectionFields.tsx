import { useId } from "react";

import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useT } from "@/i18n";

import type { useNewCollection } from "./useNewCollection";

/** The name of a new collection, which is a guide filter until that is changed. */
export function NewCollectionFields({
  draft,
  disabled = false,
}: {
  draft: ReturnType<typeof useNewCollection>;
  disabled?: boolean;
}) {
  const t = useT();
  const errorId = useId();
  const { nameId, error } = draft;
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
    </>
  );
}
