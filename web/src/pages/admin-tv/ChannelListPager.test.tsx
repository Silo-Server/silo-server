import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { ChannelListPager } from "./ChannelListPager";

afterEach(cleanup);

const previous = () => screen.getByRole("button", { name: "Previous page" });
const next = () => screen.getByRole("button", { name: "Next page" });

/**
 * What a browser does to a focused button that goes off: focus falls to the
 * page. The test DOM leaves it on the dead button and will not blur it, so
 * the tests drop it by hand, after the render that turned the button off:
 * focus is taken by an element that is then removed.
 */
function dropFocusAsABrowserDoes(button: HTMLElement) {
  expect(button).toBeDisabled();
  const sink = document.createElement("button");
  document.body.append(sink);
  sink.focus();
  sink.remove();
  expect(document.body).toHaveFocus();
}

describe("ChannelListPager", () => {
  it("hands the keyboard to Previous when Next, focused without a render since, goes off at the last page", () => {
    const go = () => {};
    const { rerender } = render(
      <ChannelListPager page={1} pages={2} settled onPrevious={go} onNext={go} />,
    );
    // Tabbed to: no render happens between the focus and the press.
    next().focus();
    fireEvent.click(next());
    rerender(<ChannelListPager page={2} pages={2} settled={false} onPrevious={go} />);
    dropFocusAsABrowserDoes(next());
    // Nothing moves while the page is on its way.
    expect(document.body).toHaveFocus();
    rerender(<ChannelListPager page={2} pages={2} settled onPrevious={go} />);
    expect(previous()).toHaveFocus();
  });

  it("gives the keyboard back to Next on a middle page, not to Previous", () => {
    const go = () => {};
    const { rerender } = render(
      <ChannelListPager page={1} pages={3} settled onPrevious={go} onNext={go} />,
    );
    next().focus();
    fireEvent.click(next());
    rerender(<ChannelListPager page={2} pages={3} settled={false} onPrevious={go} />);
    dropFocusAsABrowserDoes(next());
    rerender(<ChannelListPager page={2} pages={3} settled onPrevious={go} onNext={go} />);
    expect(next()).toHaveFocus();
  });

  it("hands the keyboard to Next when Previous goes off at the first page", () => {
    const go = () => {};
    const { rerender } = render(
      <ChannelListPager page={2} pages={3} settled onPrevious={go} onNext={go} />,
    );
    previous().focus();
    fireEvent.click(previous());
    rerender(<ChannelListPager page={1} pages={3} settled={false} onPrevious={go} />);
    dropFocusAsABrowserDoes(previous());
    rerender(<ChannelListPager page={1} pages={3} settled onPrevious={go} onNext={go} />);
    expect(next()).toHaveFocus();
  });

  it("does not take the keyboard back once it has left the pager", () => {
    const go = () => {};
    const { rerender } = render(
      <ChannelListPager page={2} pages={3} settled onPrevious={go} onNext={go} />,
    );
    next().focus();
    fireEvent.click(next());
    rerender(<ChannelListPager page={3} pages={3} settled={false} onPrevious={go} />);
    dropFocusAsABrowserDoes(next());
    rerender(<ChannelListPager page={3} pages={3} settled onPrevious={go} />);
    expect(previous()).toHaveFocus();
    // Left by hand, to the page: a later render of the pager, for whatever
    // reason, leaves the keyboard where it was put.
    previous().blur();
    expect(document.body).toHaveFocus();
    rerender(<ChannelListPager page={3} pages={3} settled onPrevious={go} />);
    rerender(<ChannelListPager page={3} pages={3} settled={false} onPrevious={go} />);
    rerender(<ChannelListPager page={3} pages={3} settled onPrevious={go} />);
    expect(document.body).toHaveFocus();
  });

  it("leaves the keyboard on whatever took it while the page was on its way", () => {
    const go = () => {};
    const view = (page: number, settled: boolean, onNext?: () => void) => (
      <>
        <input aria-label="Elsewhere" />
        <ChannelListPager page={page} pages={2} settled={settled} onPrevious={go} onNext={onNext} />
      </>
    );
    const { rerender } = render(view(1, true, go));
    next().focus();
    fireEvent.click(next());
    rerender(view(2, false));
    dropFocusAsABrowserDoes(next());
    screen.getByRole("textbox", { name: "Elsewhere" }).focus();
    rerender(view(2, true));
    expect(screen.getByRole("textbox", { name: "Elsewhere" })).toHaveFocus();
  });

  it("moves nothing for a pager that never had the keyboard", () => {
    const go = () => {};
    const { rerender } = render(
      <ChannelListPager page={1} pages={2} settled onPrevious={go} onNext={go} />,
    );
    fireEvent.click(next());
    rerender(<ChannelListPager page={2} pages={2} settled={false} onPrevious={go} />);
    rerender(<ChannelListPager page={2} pages={2} settled onPrevious={go} />);
    expect(document.body).toHaveFocus();
  });

  it("says the page only once it is the page shown", () => {
    const go = () => {};
    const { rerender } = render(
      <ChannelListPager page={1} pages={3} settled onPrevious={go} onNext={go} />,
    );
    const said = () => screen.getByRole("navigation", { name: "Pagination" }).textContent;
    expect(said()).toBe("1 / 3");
    rerender(<ChannelListPager page={2} pages={3} settled={false} onPrevious={go} />);
    expect(said()).toBe("1 / 3");
    rerender(<ChannelListPager page={2} pages={3} settled onPrevious={go} onNext={go} />);
    expect(said()).toBe("2 / 3");
  });
});
