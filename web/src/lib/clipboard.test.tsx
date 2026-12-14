import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Sheet, SheetContent, SheetTitle } from "@/components/ui/sheet";
import { copyTextToClipboard } from "./clipboard";

describe("copyTextToClipboard", () => {
  const originalClipboard = navigator.clipboard;
  const originalExecCommand = document.execCommand;

  afterEach(() => {
    Object.defineProperty(navigator, "clipboard", {
      value: originalClipboard,
      configurable: true,
    });
    document.execCommand = originalExecCommand;
  });

  it("copies through the textarea fallback from a modal dropdown menu inside a sheet", async () => {
    const user = userEvent.setup();
    Object.defineProperty(navigator, "clipboard", {
      value: undefined,
      configurable: true,
    });
    const execCommand = vi.fn(() => true);
    document.execCommand = execCommand;

    const results: Array<Promise<void>> = [];
    render(
      <Sheet open>
        <SheetContent aria-describedby={undefined}>
          <SheetTitle>Issue</SheetTitle>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button type="button">Copy menu</button>
            </DropdownMenuTrigger>
            <DropdownMenuContent>
              <DropdownMenuItem
                onSelect={() => {
                  results.push(copyTextToClipboard("copied-from-menu"));
                }}
              >
                Copy link
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </SheetContent>
      </Sheet>,
    );

    await user.click(screen.getByRole("button", { name: "Copy menu" }));
    await user.click(await screen.findByRole("menuitem", { name: "Copy link" }));

    await waitFor(() => expect(results).toHaveLength(1));
    await expect(results[0]).resolves.toBeUndefined();
    expect(execCommand).toHaveBeenCalledWith("copy");
  });
});
