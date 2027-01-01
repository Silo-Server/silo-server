import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { RequestSystemActionBody } from "@/api/requestSystem";
import {
  field,
  formResult,
  json,
  problem,
  record,
  RequestTestApp,
  requestServer,
  systemStatus,
} from "@/components/requests/requestSystem.test-support";
import type { RequestActionTarget } from "@/lib/requestActions";
import { useRequestAction } from "./useRequestAction";

const movie = { type: "create", mediaType: "movie", tmdbID: 550, title: "A Movie" } as const;

const info = field({ id: "about", type: "info", label: "This also deletes 40 files." });
const pick = field({
  id: "pick",
  type: "select",
  required: true,
  options: [
    { value: "a", label: "Option A" },
    { value: "b", label: "Option B" },
    { value: "c", label: "Option C", disabled_reason: "Not for you" },
  ],
});
const note = field({ id: "note" });

function Harness({ target, builtIn }: { target: RequestActionTarget; builtIn?: () => void }) {
  const controls = useRequestAction();
  return (
    <>
      <button
        onClick={() =>
          target.type === "create"
            ? controls.request(target, builtIn ?? (() => {}))
            : controls.start(target)
        }
      >
        Go
      </button>
      {controls.dialog}
    </>
  );
}

/** Answers previews and submissions apart, each in turn; the last one repeats. */
function plugin(previews: unknown[], submits: (() => Response | Promise<Response>)[] = []) {
  let previewed = 0;
  let submitted = 0;
  return requestServer({
    "GET /request-system/status": () => json(systemStatus()),
    "POST /request-system/actions": (body) =>
      (body as RequestSystemActionBody).preview
        ? json(previews[Math.min(previewed++, previews.length - 1)])
        : submits[Math.min(submitted++, submits.length - 1)]!(),
  });
}

function open(target: RequestActionTarget = movie, builtIn?: () => void) {
  render(
    <RequestTestApp>
      <Harness target={target} builtIn={builtIn} />
    </RequestTestApp>,
  );
  return userEvent.setup();
}

const done = () => json({ result: "done", message: "It is on its way" });

beforeEach(() => {
  vi.spyOn(toast, "success").mockReturnValue("");
  vi.spyOn(toast, "error").mockReturnValue("");
  vi.spyOn(toast, "info").mockReturnValue("");
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("requesting a title", () => {
  it("leaves the request to the built-in system while no plugin runs", async () => {
    const server = requestServer({
      "GET /request-system/status": () => json(systemStatus({ active: false })),
    });
    const builtIn = vi.fn();
    await open(movie, builtIn).click(screen.getByText("Go"));
    await waitFor(() => expect(builtIn).toHaveBeenCalledTimes(1));
    expect(server.actions()).toEqual([]);
  });

  it("sends a form with nothing to fill in straight away", async () => {
    const server = plugin([formResult([])], [done]);
    await open().click(screen.getByText("Go"));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("It is on its way"));
    expect(screen.queryByRole("dialog")).toBeNull();
    const [preview, submit] = server.actions();
    expect(preview).toMatchObject({ action_id: "create", tmdb_id: 550, preview: true });
    expect(submit!.preview).toBeUndefined();
    expect(submit!.submission_id).toBeTruthy();
  });

  it("shows a form that only has something to say before it sends", async () => {
    const server = plugin([formResult([info])], [done]);
    const user = open();
    await user.click(screen.getByText("Go"));
    expect(await screen.findByText("This also deletes 40 files.")).toBeInTheDocument();
    expect(server.actions()).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "Send it" }));
    await waitFor(() => expect(server.actions()).toHaveLength(2));
  });

  it("skips an unknown optional field and never sends a value for it", async () => {
    const server = plugin(
      [formResult([field({ id: "future", type: "hologram", default: "x" }), note])],
      [done],
    );
    const user = open();
    await user.click(screen.getByText("Go"));
    await user.type(await screen.findByLabelText("Field note"), "hello");
    expect(screen.queryByText("Field future")).toBeNull();
    await user.click(screen.getByRole("button", { name: "Send it" }));
    await waitFor(() => expect(server.actions()).toHaveLength(2));
    expect(server.actions()[1]!.values).toEqual({ note: "hello" });
  });

  it("sends a list the person emptied, not one it leaves out", async () => {
    const seasons = field({
      id: "seasons",
      type: "multiselect",
      default: ["2"],
      options: [
        { value: "1", label: "Season 1" },
        { value: "2", label: "Season 2" },
      ],
    });
    const server = plugin([formResult([seasons])], [done]);
    const user = open();
    await user.click(screen.getByText("Go"));
    await user.click(await screen.findByRole("checkbox", { name: "Season 2" }));
    await user.click(screen.getByRole("button", { name: "Send it" }));
    await waitFor(() => expect(server.actions()).toHaveLength(2));
    expect(server.actions()[1]!.values).toEqual({ seasons: [] });
  });

  it("can't finish a form with an unknown required field", async () => {
    const server = plugin([
      formResult([field({ id: "future", type: "hologram", required: true }), note]),
    ]);
    const user = open();
    await user.click(screen.getByText("Go"));
    expect(await screen.findByRole("alert")).toBeInTheDocument();
    const send = screen.getByRole("button", { name: "Send it" });
    expect(send).toBeDisabled();
    await user.type(screen.getByLabelText("Field note"), "x{Enter}");
    expect(server.actions()).toHaveLength(1);
  });

  it("puts what the plugin refuses at its field and moves focus there", async () => {
    plugin(
      [formResult([note, field({ id: "other" })])],
      [() => json({ result: "invalid", field_errors: { other: "Too short" } })],
    );
    const user = open();
    await user.click(screen.getByText("Go"));
    await user.click(await screen.findByRole("button", { name: "Send it" }));
    const box = screen.getByLabelText("Field other");
    await waitFor(() => expect(box).toHaveFocus());
    expect(box).toHaveAccessibleDescription("Too short");
    expect(box).toBeInvalid();
  });

  it("asks for the form again with the values so far, and keeps what still fits", async () => {
    const reloading = field({ id: "more", type: "toggle", reloads: true });
    const server = plugin(
      [formResult([note, reloading]), formResult([note, reloading, field({ id: "extra" })])],
      [done],
    );
    const user = open();
    await user.click(screen.getByText("Go"));
    await user.type(await screen.findByLabelText("Field note"), "kept");
    await user.click(screen.getByRole("switch", { name: "Field more" }));
    await screen.findByLabelText("Field extra");
    expect(server.actions()[1]).toMatchObject({
      preview: true,
      values: { note: "kept", more: true },
    });
    expect(screen.getByLabelText("Field note")).toHaveValue("kept");
    expect(screen.getByRole("switch", { name: "Field more" })).toBeChecked();
  });

  it.each([
    ["sends when submit is pressed while the form is read", [], 1],
    ["shows what a newly read form asks before sending it", [field({ id: "extra" })], 0],
  ])("%s", async (_name, added, sent) => {
    const text = field({ id: "note", reloads: true });
    const server = plugin([formResult([text]), formResult([text, ...added])], [done]);
    const user = open();
    await user.click(screen.getByText("Go"));
    await user.type(await screen.findByLabelText("Field note"), "x");
    // Leaving the field reads the form again, in the middle of this click.
    await user.click(screen.getByRole("button", { name: "Send it" }));
    if (sent) await waitFor(() => expect(toast.success).toHaveBeenCalled());
    else expect(await screen.findByLabelText("Field extra")).toBeInTheDocument();
    const submitted = server.actions().filter((body) => !body.preview);
    expect(submitted.map((body) => body.values)).toEqual(sent ? [{ note: "x" }] : []);
  });

  it("reads the form again for text typed while it was being read", async () => {
    const text = field({ id: "note", reloads: true });
    let land = () => {};
    const server = requestServer({
      "GET /request-system/status": () => json(systemStatus()),
      "POST /request-system/actions": (body) => {
        const answer = json(formResult([text]));
        return (body as RequestSystemActionBody).values?.note === "a"
          ? new Promise<Response>((resolve) => (land = () => resolve(answer)))
          : answer;
      },
    });
    const user = open();
    await user.click(screen.getByText("Go"));
    const box = await screen.findByLabelText("Field note");
    await user.type(box, "a");
    await user.tab();
    await screen.findByText("Updating form…");
    await user.type(box, "b");
    land();
    await waitFor(() => expect(screen.queryByText("Updating form…")).toBeNull());
    await user.tab();
    await waitFor(() => expect(server.actions()).toHaveLength(3));
    expect(server.actions()[2]).toMatchObject({ preview: true, values: { note: "ab" } });
    // Nothing was typed since, so leaving it once more reads nothing.
    await user.click(box);
    await user.tab();
    await act(async () => {});
    expect(server.actions()).toHaveLength(3);
  });

  it("leaves the next form open when an earlier one gets its answer", async () => {
    let land = (_answer: Response) => {};
    plugin([formResult([note])], [() => new Promise<Response>((resolve) => (land = resolve))]);
    const user = open();
    await user.click(screen.getByText("Go"));
    await user.click(await screen.findByRole("button", { name: "Send it" }));
    await user.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await user.click(screen.getByText("Go"));
    await user.type(await screen.findByLabelText("Field note"), "typed since");
    land(done());
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("It is on its way"));
    expect(screen.getByLabelText("Field note")).toHaveValue("typed since");
  });

  it("gives up on a form that never comes, so the next click works", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let previews = 0;
    requestServer({
      "GET /request-system/status": () => json(systemStatus()),
      "POST /request-system/actions": () =>
        previews++ ? json(formResult([note])) : new Promise<Response>(() => {}),
    });
    open();
    fireEvent.click(screen.getByText("Go"));
    await waitFor(() => expect(previews).toBe(1));
    await act(() => vi.advanceTimersByTimeAsync(31_000));
    await waitFor(() => expect(toast.error).toHaveBeenCalled());
    fireEvent.click(screen.getByText("Go"));
    expect(await screen.findByLabelText("Field note")).toBeInTheDocument();
  });

  it("returns focus to the button when the form is cancelled", async () => {
    plugin([formResult([note])]);
    const user = open();
    await user.click(screen.getByText("Go"));
    await user.click(await screen.findByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.getByText("Go")).toHaveFocus());
  });

  it("reads the form again when the request went stale, without losing the values", async () => {
    const server = plugin(
      [formResult([note])],
      [() => json({ result: "stale", record_id: "record-9" }), done],
    );
    const user = open();
    await user.click(screen.getByText("Go"));
    await user.type(await screen.findByLabelText("Field note"), "kept");
    await user.click(screen.getByRole("button", { name: "Send it" }));
    await waitFor(() => expect(server.actions()).toHaveLength(3));
    expect(server.actions()[2]).toMatchObject({ preview: true, values: { note: "kept" } });
    expect(await screen.findByLabelText("Field note")).toHaveValue("kept");
  });
});

describe("submission ids", () => {
  const lost = () => Promise.reject(new TypeError("Failed to fetch"));
  const ids = (server: ReturnType<typeof plugin>) =>
    server
      .actions()
      .filter((body) => !body.preview)
      .map((body) => body.submission_id);

  async function sendTwice(first: () => Response | Promise<Response>, edit?: string) {
    const server = plugin([formResult([note])], [first, done]);
    const user = open();
    await user.click(screen.getByText("Go"));
    await user.type(await screen.findByLabelText("Field note"), "one");
    await user.click(screen.getByRole("button", { name: "Send it" }));
    await screen.findByRole("alert");
    if (edit) await user.type(screen.getByLabelText("Field note"), edit);
    await user.click(screen.getByRole("button", { name: "Send it" }));
    await waitFor(() => expect(ids(server)).toHaveLength(2));
    return ids(server);
  }

  it("repeats an attempt whose answer got lost under the same id", async () => {
    const [first, second] = await sendTwice(lost);
    expect(second).toBe(first);
  });

  it("repeats one the server is still working on under the same id", async () => {
    const running = () => problem("conflict", 409, {}, { "Retry-After": "2" });
    const [first, second] = await sendTwice(running);
    expect(second).toBe(first);
  });

  it("uses a new id after a change", async () => {
    const [first, second] = await sendTwice(lost, " more");
    expect(second).not.toBe(first);
  });

  it("uses a new id after an answer, which the server would only repeat", async () => {
    const refused = () => json({ result: "refused", message: "Not today" });
    const [first, second] = await sendTwice(refused);
    expect(second).not.toBe(first);
  });
});

describe("acting on a request", () => {
  const cancel = { id: "stop", kind: "cancel", label: "Withdraw", confirm_text: "Really?" };

  it("asks first, then sends the revision that was on screen", async () => {
    const server = plugin([], [done]);
    const user = open({ type: "record", record: record(), action: cancel });
    await user.click(screen.getByText("Go"));
    expect(await screen.findByRole("alertdialog")).toHaveTextContent("Really?");
    expect(server.actions()).toEqual([]);
    await user.click(screen.getByRole("button", { name: "Withdraw" }));
    await waitFor(() => expect(server.actions()).toHaveLength(1));
    expect(server.actions()[0]).toMatchObject({
      action_id: "stop",
      kind: "cancel",
      record_id: "record-1",
      record_revision: 3,
    });
  });

  it("says so and reads again when someone else changed the request", async () => {
    plugin([], [() => json({ result: "stale", record_id: "record-1" })]);
    const user = open({
      type: "record",
      record: record(),
      action: { ...cancel, confirm_text: undefined },
    });
    await user.click(screen.getByText("Go"));
    await waitFor(() => expect(toast.info).toHaveBeenCalled());
    expect(toast.success).not.toHaveBeenCalled();
  });

  it("shows what an action that asks for input has to say, even with nothing to fill in", async () => {
    const server = plugin([formResult([])], [done]);
    const user = open({
      type: "record",
      record: record(),
      action: { id: "decline", kind: "decline", label: "Decline", needs_input: true },
    });
    await user.click(screen.getByText("Go"));
    expect(await screen.findByRole("dialog")).toBeInTheDocument();
    expect(server.actions()).toHaveLength(1);
  });

  it("blocks a required choice left open", async () => {
    const server = plugin([formResult([pick])], [done]);
    const user = open({
      type: "record",
      record: record(),
      action: { id: "decline", kind: "decline", label: "Decline", needs_input: true },
    });
    await user.click(screen.getByText("Go"));
    await user.click(await screen.findByRole("button", { name: "Send it" }));
    expect(screen.getByRole("combobox", { name: /Field pick/ })).toBeInvalid();
    expect(server.actions()).toHaveLength(1);
  });
});

it.each(["Request “A Movie” (1999)", "Ask for it"])("names the title once: %s", async (title) => {
  plugin([{ result: "form", form: { title, submit_label: "Request", fields: [pick] } }]);
  await open().click(screen.getByRole("button", { name: "Go" }));
  const dialog = await screen.findByRole("dialog");
  expect(dialog.textContent?.match(/A Movie/g)).toHaveLength(1);
});
