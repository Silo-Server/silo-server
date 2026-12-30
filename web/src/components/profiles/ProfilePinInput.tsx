import type * as React from "react";

import { Input } from "@/components/ui/input";

type ProfilePinInputProps = Omit<
  React.ComponentProps<typeof Input>,
  "type" | "inputMode" | "autoComplete"
>;

/**
 * Masked numeric input for profile PINs. Asks password managers to leave the
 * field alone: a PIN guards a profile inside a signed-in account and is not a
 * login credential.
 *
 * Keep `one-time-code`: browsers and Bitwarden ignore `autocomplete="off"` on
 * password inputs, and Bitwarden skips its `data-bwignore` opt-out by default.
 * The data attributes are other managers' opt-outs.
 */
export function ProfilePinInput(props: ProfilePinInputProps) {
  return (
    <Input
      {...props}
      type="password"
      inputMode="numeric"
      autoComplete="one-time-code"
      data-bwignore="true"
      data-1p-ignore="true"
      data-lpignore="true"
      data-protonpass-ignore="true"
      data-form-type="other"
    />
  );
}
