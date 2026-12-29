// @vitest-environment jsdom

import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import type { PluginConfigSchema } from "@/api/types";

import { PluginConfigForm } from "./PluginConfigForm";
import { field } from "./adminFormField.test-support";

const schema: PluginConfigSchema = {
  key: "account",
  title: "Account",
  json_schema: "{}",
  required: true,
  admin_form: {
    fields: [
      field("api_key", "API Key", "PASSWORD", { secret: true }),
      field("region", "Region", "TEXT"),
    ],
  },
};

describe("PluginConfigForm secrets", () => {
  it.each([
    ["a secret textarea", field("token", "Token", "TEXTAREA", { secret: true })],
    ["a multiline password", field("token", "Token", "PASSWORD", { multiline: true, rows: 6 })],
  ])("masks %s in a single-line input", (_name, token) => {
    render(
      <PluginConfigForm schema={{ ...schema, admin_form: { fields: [token] } }} onSave={vi.fn()} />,
    );

    expect(screen.getByLabelText("Token")).toHaveAttribute("type", "password");
    expect(screen.queryByRole("textbox", { name: "Token" })).toBeNull();
  });

  it("shows redacted saved state and only clears through an explicit action", async () => {
    const onSave = vi.fn();
    render(
      <PluginConfigForm
        schema={schema}
        value={{ region: "us-east" }}
        configuredSecrets={["api_key"]}
        onSave={onSave}
      />,
    );

    expect(screen.getByLabelText("API Key")).toHaveAttribute(
      "placeholder",
      "Saved secret — leave blank to keep",
    );
    expect(screen.getByText("API Key: saved")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Save config" }));
    expect(onSave).toHaveBeenLastCalledWith(
      "account",
      expect.objectContaining({ region: "us-east" }),
      [],
    );

    await userEvent.click(screen.getByRole("button", { name: "Clear saved secret" }));
    await userEvent.click(screen.getByRole("button", { name: "Save config" }));
    expect(onSave).toHaveBeenLastCalledWith(
      "account",
      expect.objectContaining({ region: "us-east" }),
      ["api_key"],
    );
  });

  it("sends an emptied field as an explicit clear so the stored value goes", async () => {
    const onSave = vi.fn();
    render(
      <PluginConfigForm
        schema={schema}
        value={{ region: "us-east" }}
        configuredSecrets={["api_key"]}
        onSave={onSave}
      />,
    );

    await userEvent.clear(screen.getByLabelText("Region"));
    await userEvent.click(screen.getByRole("button", { name: "Save config" }));
    const [, value, clearSecrets] = onSave.mock.lastCall!;
    expect(value).toEqual({ region: "" });
    expect(clearSecrets).toEqual([]);
  });

  it("keeps numeric-looking string selections as strings when the schema says so", async () => {
    const onSave = vi.fn();
    render(
      <PluginConfigForm
        schema={{
          key: "routing",
          title: "Routing",
          json_schema: JSON.stringify({
            type: "object",
            properties: { tags: { type: "array", items: { type: "string" } } },
          }),
          required: false,
          admin_form: {
            fields: [
              field("tags", "Tags", "MULTI_SELECT", {
                options: [
                  { value: "001", label: "Tag 001" },
                  { value: "123", label: "Tag 123" },
                ],
              }),
            ],
          },
        }}
        onSave={onSave}
      />,
    );

    await userEvent.click(screen.getByRole("button", { name: "Tag 001" }));
    await userEvent.click(screen.getByRole("button", { name: "Tag 123" }));
    await userEvent.click(screen.getByRole("button", { name: "Save config" }));
    expect(onSave).toHaveBeenLastCalledWith("routing", { tags: ["001", "123"] }, []);
  });
});
