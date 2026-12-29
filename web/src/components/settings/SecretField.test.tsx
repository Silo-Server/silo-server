import { useState } from "react";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import { SecretField } from "@/components/settings/SecretField";

function Harness({
  configured,
  onChange,
  onKeep,
}: {
  configured: boolean;
  onChange?: (value: string) => void;
  onKeep?: () => void;
}) {
  const [value, setValue] = useState("");
  return (
    <SecretField
      label="Secret key"
      value={value}
      configured={configured}
      onChange={(next) => {
        setValue(next);
        onChange?.(next);
      }}
      onKeep={onKeep}
    />
  );
}

describe("SecretField", () => {
  it("delegates emptying the input to onKeep so the parent's draft stays authoritative", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    const onKeep = vi.fn();
    render(<Harness configured onChange={onChange} onKeep={onKeep} />);

    const input = screen.getByLabelText("Secret key");
    await user.type(input, "x");
    onChange.mockClear();

    // Deleting back to empty means "keep the saved secret" — the parent
    // reverts its draft instead of staging "" (which would clear on save).
    await user.clear(input);
    expect(onKeep).toHaveBeenCalled();
    expect(onChange).not.toHaveBeenCalledWith("");
  });
});
