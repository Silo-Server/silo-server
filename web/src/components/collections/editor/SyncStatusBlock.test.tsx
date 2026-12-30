import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { AppIntlProvider, createAppIntl, type Messages } from "@/i18n";
import english from "@/locales/en.json";
// CI's web tests check out only the English and pseudo-English catalogs.
import pseudo from "@/locales/en-XA.json";

import { SyncFailedCallout } from "./SyncStatusBlock";

afterEach(cleanup);

const KEY = "web.collections.copy.needsMDBListKey";
const sync = { status: "warning", message: "", reason: "mdblist_api_key_required", schedule: "" };

function Callout({ intl }: { intl: ReturnType<typeof createAppIntl> }) {
  return (
    <AppIntlProvider intl={intl}>
      <SyncFailedCallout sync={sync} itemCount={0} syncing={false} />
    </AppIntlProvider>
  );
}

describe("SyncFailedCallout", () => {
  it("names the MDBList key in the language shown now, not the one the list loaded in", () => {
    const englishIntl = createAppIntl("en", english as unknown as Messages);
    const pseudoIntl = createAppIntl("en-XA", pseudo as unknown as Messages);
    const { rerender } = render(<Callout intl={englishIntl} />);
    const callout = screen.getByRole("alert");
    expect(callout.textContent).toContain(englishIntl.formatMessage({ id: KEY }));

    rerender(<Callout intl={pseudoIntl} />);
    expect(screen.getByRole("alert")).toBe(callout);
    expect(callout.textContent).toContain(pseudoIntl.formatMessage({ id: KEY }));
  });
});
