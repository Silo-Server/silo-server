import { fireEvent, render, screen } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { MoreOptions } from "./MoreOptions";

function open(props: Partial<Parameters<typeof MoreOptions>[0]> = {}) {
  const onItemLimitChange = vi.fn();
  render(<MoreOptions itemLimit={80} onItemLimitChange={onItemLimitChange} {...props} />);
  fireEvent.click(screen.getByRole("button", { name: /More options/ }));
  return { onItemLimitChange, box: screen.getByRole("spinbutton") as HTMLInputElement };
}

describe("a row's More options", () => {
  it("counts an On Now row's channels, at most 50", () => {
    const { onItemLimitChange, box } = open({ channels: true });
    expect(screen.getByText("Number of channels")).toBeInTheDocument();
    expect(screen.getByText("The most channels the row shows, up to 50.")).toBeInTheDocument();
    expect(box.value).toBe("50");
    expect(box.max).toBe("50");
    fireEvent.change(box, { target: { value: "60" } });
    expect(onItemLimitChange).not.toHaveBeenCalled();
    fireEvent.change(box, { target: { value: "40" } });
    expect(onItemLimitChange).toHaveBeenCalledWith(40);
  });

  it("counts another row's titles, up to 100", () => {
    const { onItemLimitChange, box } = open();
    expect(screen.getByText("Number of titles")).toBeInTheDocument();
    expect(box.value).toBe("80");
    fireEvent.change(box, { target: { value: "100" } });
    expect(onItemLimitChange).toHaveBeenCalledWith(100);
  });
});
