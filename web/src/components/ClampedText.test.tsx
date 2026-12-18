import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { ClampedText } from "./ClampedText";

describe("ClampedText", () => {
  it("renders metadata with dir=auto and bidi-text", () => {
    render(<ClampedText as="p" kind="metadata" text="Season overview" className="line-clamp-3" />);
    const el = screen.getByText("Season overview");
    expect(el.tagName).toBe("P");
    expect(el).toHaveAttribute("dir", "auto");
    expect(el).toHaveClass("bidi-text", "line-clamp-3");
  });

  it("renders names with dir=auto, align-with-page, and supports h1 headings", () => {
    render(<ClampedText as="h1" kind="name" text="My Collection" className="line-clamp-2" />);
    const el = screen.getByRole("heading", { level: 1, name: "My Collection" });
    expect(el).toHaveAttribute("dir", "auto");
    expect(el).toHaveClass("align-with-page", "line-clamp-2");
  });
});
