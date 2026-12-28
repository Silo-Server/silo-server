// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { ChannelNumber } from "./ChannelNumber";

afterEach(cleanup);

describe("a channel's number", () => {
  it("reads a mixed channel number from left to right", () => {
    render(<ChannelNumber number="1203-12A" />);
    expect(screen.getByText("1203-12A")).toHaveAttribute("dir", "ltr");
  });

  it("draws nothing for a channel without one", () => {
    const { container } = render(<ChannelNumber number={undefined} />);
    expect(container).toBeEmptyDOMElement();
    cleanup();
    expect(render(<ChannelNumber number="" />).container).toBeEmptyDOMElement();
  });

  it("hides the number spacer from assistive technology", () => {
    const { container } = render(
      <div className="group/lineup" data-numbered="">
        <ChannelNumber number={undefined} aligned />
      </div>,
    );
    const place = container.querySelector("[data-channel-number-place]")!;
    expect(place).toBeEmptyDOMElement();
    expect(place).toHaveAttribute("aria-hidden", "true");
    expect(screen.queryByTestId("channel-number")).toBeNull();
  });
});
