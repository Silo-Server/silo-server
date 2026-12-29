import { render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ChatGPTModelField } from "./ChatGPTConnection";

const status = vi.hoisted(() => ({ value: {} as object }));
vi.mock("@/hooks/queries/admin/chatgpt", () => ({
  useChatGPTStatus: () => status.value,
  useChatGPTModels: () => ({ data: { models: [{ id: "gpt-a", name: "GPT A" }] } }),
}));

function signedIn(accounts: object[]) {
  status.value = { data: { active_client_id: "app", accounts }, isPending: false, isError: false };
}

const PROVIDERS_NOTE = /under Providers/i;

describe("ChatGPTModelField", () => {
  beforeEach(() => signedIn([{ client_id: "app", connected: true, email: "a@example.test" }]));

  it("points to the account's row under Providers", () => {
    render(<ChatGPTModelField model="gpt-a" onModelChange={vi.fn()} />);
    expect(screen.getByRole("combobox")).toHaveTextContent("GPT A");
    expect(screen.getByText(PROVIDERS_NOTE)).toBeInTheDocument();
  });

  it("is only the picker beside the connection, as in first-run setup", () => {
    render(<ChatGPTModelField model="gpt-a" onModelChange={vi.fn()} besideConnection />);
    expect(screen.getByRole("combobox")).toHaveTextContent("GPT A");
    expect(screen.queryByText(PROVIDERS_NOTE)).not.toBeInTheDocument();
  });

  it("leaves signing in to the connection beside it", () => {
    signedIn([]);
    const { container } = render(
      <ChatGPTModelField model="" onModelChange={vi.fn()} besideConnection />,
    );
    expect(container).toBeEmptyDOMElement();
  });
});
