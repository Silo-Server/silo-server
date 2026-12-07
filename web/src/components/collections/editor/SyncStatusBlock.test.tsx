import { cleanup, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it } from "vitest";

import { AppIntlProvider, createAppIntl, type Messages } from "@/i18n";
import english from "@/locales/en.json";
// CI's web tests check out only the English and pseudo-English catalogs.
import pseudo from "@/locales/en-XA.json";

import { SyncFailedCallout } from "./SyncStatusBlock";

afterEach(cleanup);

function inLanguage(tag: string, messages: Messages) {
  const intl = createAppIntl(tag, messages);
  return function Wrapper({ children }: { children: ReactNode }) {
    return <AppIntlProvider intl={intl}>{children}</AppIntlProvider>;
  };
}

describe("SyncFailedCallout", () => {
  it("names the MDBList key in the language shown now, not the one the list loaded in", () => {
    const sync = {
      status: "warning",
      message: "",
      reason: "mdblist_api_key_required",
      schedule: "",
    };
    const { rerender } = render(<SyncFailedCallout sync={sync} itemCount={0} syncing={false} />, {
      wrapper: inLanguage("en", english as unknown as Messages),
    });
    expect(screen.getByRole("alert").textContent).toMatch(/Add an MDBList API key/);

    const Pseudo = inLanguage("en-XA", pseudo as unknown as Messages);
    rerender(
      <Pseudo>
        <SyncFailedCallout sync={sync} itemCount={0} syncing={false} />
      </Pseudo>,
    );
    expect(screen.getByRole("alert").textContent).toMatch(/Åđđ åñ ṀĐƁĻîšţ ÅÞÎ ķéý/);
  });
});
