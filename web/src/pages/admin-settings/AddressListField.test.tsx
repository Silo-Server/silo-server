import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { useSettingsForm } from "@/hooks/useSettingsForm";

import { AddressListField } from "./AddressListField";

const { serverSettings } = vi.hoisted(() => ({
  serverSettings: { current: {} as Record<string, string> },
}));

vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: serverSettings.current, isLoading: false }),
  useAdminSensitiveStatus: () => ({
    data: { configured: [], managed_by_env: [] },
    isError: false,
  }),
  useUpdateServerSettings: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useCheckAdminSettingsConnection: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));

const KEY = "direct_connections.announced_endpoints";

/** The editor on the real settings form, with the form's staged count beside it. */
function Harness() {
  const form = useSettingsForm({ keys: [KEY] });
  return (
    <>
      <AddressListField
        label="Announced endpoints"
        description="Extra addresses."
        addLabel="Add address"
        placeholder="home.example.net:51820"
        value={form.getValue(KEY)}
        onChange={(value) => form.setValue(KEY, value)}
        dirty={form.isDirty(KEY)}
      />
      <button type="button" onClick={form.discard}>
        Discard
      </button>
      <p>{`${form.dirtyCount} staged`}</p>
    </>
  );
}

const inputs = () => screen.getAllByRole("textbox");
const addButton = () => screen.getByRole("button", { name: "Add address" });
const removeButtons = () => screen.getAllByRole("button", { name: "Remove" });

describe("AddressListField", () => {
  beforeEach(() => {
    serverSettings.current = { [KEY]: "a.example.net:1,b.example.net:2" };
  });

  it("rebuilds the rows when another administrator changes a clean key", () => {
    serverSettings.current = {
      [KEY]: Array.from({ length: 8 }, (_, i) => `h${i + 1}.example.net:${i + 1}`).join(","),
    };
    const { rerender } = render(<Harness />);
    expect(inputs()).toHaveLength(8);
    expect(addButton()).toBeDisabled();

    serverSettings.current = { [KEY]: "x.example.net:1,y.example.net:2" };
    rerender(<Harness />);

    expect(inputs().map((input) => (input as HTMLInputElement).value)).toEqual([
      "x.example.net:1",
      "y.example.net:2",
    ]);
    expect(addButton()).toBeEnabled();
  });

  it("rebuilds the rows to the saved value on Discard of a dirty key", async () => {
    render(<Harness />);

    await userEvent.click(addButton());
    await userEvent.type(inputs()[2]!, "c.example.net:3");
    expect(inputs()).toHaveLength(3);
    expect(screen.getByText("1 staged")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Discard" }));

    expect(inputs().map((input) => (input as HTMLInputElement).value)).toEqual([
      "a.example.net:1",
      "b.example.net:2",
    ]);
    expect(screen.getByText("0 staged")).toBeInTheDocument();
  });

  it("keeps the row being typed in when an edit returns to the saved text", async () => {
    serverSettings.current = { [KEY]: "a.example.net:1" };
    render(<Harness />);

    await userEvent.click(addButton());
    await userEvent.type(inputs()[1]!, "x");
    expect(screen.getByText("1 staged")).toBeInTheDocument();
    await userEvent.type(inputs()[1]!, "{Backspace}");

    expect(inputs()).toHaveLength(2);
    expect(screen.getByText("0 staged")).toBeInTheDocument();
  });

  it("puts each entry of a pasted list in its own row", async () => {
    serverSettings.current = { [KEY]: "a.example.net:1" };
    render(<Harness />);

    await userEvent.click(addButton());
    await userEvent.click(inputs()[1]!);
    await userEvent.paste("b.example.net:2, c.example.net:3");

    expect(inputs().map((input) => (input as HTMLInputElement).value)).toEqual([
      "a.example.net:1",
      "b.example.net:2",
      "c.example.net:3",
    ]);
    expect(inputs()[2]).toHaveFocus();
    await userEvent.click(removeButtons()[1]!);
    expect(inputs().map((input) => (input as HTMLInputElement).value)).toEqual([
      "a.example.net:1",
      "c.example.net:3",
    ]);
  });

  it("moves focus to the new row, a neighbouring row, then Add", async () => {
    render(<Harness />);

    await userEvent.click(addButton());
    expect(inputs()[2]).toHaveFocus();

    await userEvent.click(removeButtons()[1]!);
    expect(inputs()).toHaveLength(2);
    expect(inputs()[1]).toHaveFocus();

    await userEvent.click(removeButtons()[1]!);
    expect(inputs()).toHaveLength(1);
    expect(inputs()[0]).toHaveFocus();

    await userEvent.click(removeButtons()[0]!);
    expect(screen.queryAllByRole("textbox")).toHaveLength(0);
    expect(addButton()).toHaveFocus();
  });
});
