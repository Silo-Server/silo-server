// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { useSidebarImmersion, useSidebarImmersionAsked } from "./sidebarImmersion";

afterEach(cleanup);

function Page({ wanted }: { wanted: boolean }) {
  useSidebarImmersion(wanted);
  return null;
}
function Shell() {
  return <p data-testid="asked">{String(useSidebarImmersionAsked())}</p>;
}
const asked = () => screen.getByTestId("asked").textContent;

describe("a page that asks for the sidebar's room", () => {
  it("has it while it asks, and gives it back when it stops or leaves", () => {
    const view = render(
      <>
        <Shell />
        <Page wanted={false} />
      </>,
    );
    expect(asked()).toBe("false");
    view.rerender(
      <>
        <Shell />
        <Page wanted />
      </>,
    );
    expect(asked()).toBe("true");
    view.rerender(
      <>
        <Shell />
        <Page wanted={false} />
      </>,
    );
    expect(asked()).toBe("false");
    view.rerender(
      <>
        <Shell />
        <Page wanted />
      </>,
    );
    // The page is left: nothing asks any more.
    view.rerender(<Shell />);
    expect(asked()).toBe("false");
  });

  it("keeps the room while any page still asks", () => {
    const view = render(
      <>
        <Shell />
        <Page wanted />
        <Page wanted />
      </>,
    );
    view.rerender(
      <>
        <Shell />
        <Page wanted />
        <Page wanted={false} />
      </>,
    );
    expect(asked()).toBe("true");
  });
});
