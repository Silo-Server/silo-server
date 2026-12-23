import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { RequestSystemField } from "@/api/requestSystem";
import {
  field,
  json,
  problem,
  RequestTestApp,
  requestServer,
} from "@/components/requests/requestSystem.test-support";
import { RequestSystemRulesGroup } from "./RequestSystemRules";

const RULES = "/admin/request-system/rules";
const anime = {
  id: "1",
  media_type: "movie",
  name: "Anime",
  enabled: true,
  conditions: { anime: true },
  values: { server: "b", "folder.b": "/anime" },
};
const old = {
  ...anime,
  id: "2",
  name: "Old",
  conditions: { year_to: 1970 },
  values: { server: "a" },
};
const list = {
  supported: true,
  described: true,
  media_types: [
    {
      media_type: "movie",
      conditions: ["anime", "year", "requester", "keyword"],
      requestable: true,
    },
    {
      media_type: "audiobook",
      name: "Audiobooks",
      conditions: ["year", "requester"],
      requestable: true,
    },
  ],
  rules: [
    { ...anime, summary: "Second server, folder /anime" },
    { ...old, problem: "Its server was removed." },
  ],
};

const servers = (chosen: string): RequestSystemField[] => [
  field({
    id: "server",
    type: "select",
    label: "Server",
    reloads: true,
    default: chosen,
    options: [
      { value: "a", label: "Server A" },
      { value: "b", label: "Server B" },
    ],
  }),
  // Each server has folders of its own.
  field({
    id: `folder.${chosen}`,
    type: "select",
    label: "Folder",
    options: [
      { value: "/anime", label: `/anime on ${chosen}` },
      { value: "/other", label: `/other on ${chosen}` },
    ],
  }),
];
/** The plugin's form for the server chosen so far. */
const form = (body: unknown) => {
  const { values = {} } = body as { values?: Record<string, string> };
  return json({ form: { title: "", submit_label: "", fields: servers(values.server ?? "a") } });
};
const tagged = (rule: object, etag = "1") => json(rule, 200, { ETag: `"${etag}"` });

function open(routes: Parameters<typeof requestServer>[0] = {}) {
  const server = requestServer({
    [`GET ${RULES}`]: () => json(list),
    [`GET ${RULES}/1`]: () => tagged(anime),
    [`GET ${RULES}/2`]: () => tagged(old),
    [`POST ${RULES}/form`]: form,
    ...routes,
  });
  render(
    <RequestTestApp>
      <RequestSystemRulesGroup
        system={{ plugin_id: "a.plugin", capability_id: "requests" }}
        plugin="The Plugin"
        requestsEnabled={false}
      />
    </RequestTestApp>,
  );
  return { server, user: userEvent.setup() };
}

async function choose(name: string, label: string) {
  fireEvent.keyDown(await screen.findByRole("combobox", { name }), { key: "ArrowDown" });
  fireEvent.click(await screen.findByRole("option", { name: label }));
}

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
  Element.prototype.hasPointerCapture = vi.fn(() => false);
  vi.spyOn(toast, "success").mockReturnValue("");
  vi.spyOn(toast, "error").mockReturnValue("");
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("Rules for a request plugin", () => {
  it("shows what each rule matches, what the plugin makes of it, and what is wrong with it", async () => {
    open();
    const [first, second] = within(await screen.findByRole("list", { name: "Movie rules" }))
      .getAllByRole("listitem")
      .filter((item) => item.querySelector("[role=switch]"));
    expect(first).toHaveTextContent("When a movie is anime");
    expect(first).toHaveTextContent("Second server, folder /anime");
    expect(second).toHaveTextContent("Its server was removed.");
  });

  it("keeps the rules of a type the plugin stopped taking, to turn off or delete", async () => {
    const [movies, audiobooks] = list.media_types;
    const { user } = open({
      [`GET ${RULES}`]: () =>
        json({ ...list, media_types: [audiobooks, { ...movies, requestable: false }] }),
    });
    fireEvent.mouseDown(await screen.findByRole("tab", { name: "Movies" }));
    const rules = await screen.findByRole("list", { name: "Movie rules" });
    expect(screen.getByText(/^The Plugin .*rules/)).toBeVisible();
    expect(within(rules).getByRole("switch", { name: /Anime/ })).toBeEnabled();
    expect(within(rules).queryByRole("button", { name: /^Anime/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Add rule" })).toBeNull();
    expect(screen.queryByRole("combobox", { name: "Title" })).toBeNull();
    await user.click(within(rules).getByRole("button", { name: /More.*Anime/ }));
    expect(await screen.findByRole("menuitem", { name: "Delete" })).toBeVisible();
    expect(screen.queryByRole("menuitem", { name: "Edit" })).toBeNull();
  });

  it("is not there while the plugin takes no rules", async () => {
    const { server } = open({
      [`GET ${RULES}`]: () => json({ ...list, supported: false, media_types: [] }),
    });
    await waitFor(() => expect(server.sent(`GET ${RULES}`)).toHaveLength(1));
    await waitFor(() => expect(screen.queryByText("Rules")).toBeNull());
    expect(screen.queryByRole("button", { name: "Add rule" })).toBeNull();
  });

  it("starts from a common rule, asks for the form of the chosen server, and sends only its fields", async () => {
    const { server, user } = open({
      [`POST ${RULES}`]: () => json({ ...anime, id: "3" }, 201, { ETag: '"1"' }),
    });
    await user.click(await screen.findByRole("button", { name: "Add rule" }));
    await user.click(await screen.findByRole("button", { name: /^Anime/ }));
    expect(await screen.findByLabelText("Name")).toHaveValue("Anime");
    await choose("Folder", "/other on a");
    await choose("Server", "Server B");
    await waitFor(() => expect(screen.queryByText("Updating form…")).toBeNull());
    await choose("Folder", "/anime on b");
    await user.click(screen.getByRole("button", { name: "Add rule" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(server.sent(`POST ${RULES}`)).toEqual([
      {
        media_type: "movie",
        name: "Anime",
        enabled: true,
        conditions: { anime: true },
        values: { server: "b", "folder.b": "/anime" },
      },
    ]);
  });

  it("puts a refusal at its field and keeps the edits when someone else saved first", async () => {
    let answer = () =>
      problem("validation_failed", 422, {
        errors: [
          { location: "body.values.folder.b", code: "invalid", detail: "That folder is gone." },
          { location: "body.conditions", code: "invalid", detail: "Add at least one condition." },
        ],
      });
    let stored = tagged(anime);
    const { server, user } = open({
      [`GET ${RULES}/1`]: () => stored,
      [`PUT ${RULES}/1`]: () => answer(),
    });
    await user.click(await screen.findByRole("button", { name: /^Anime/ }));
    const name = await screen.findByLabelText("Name");
    await user.clear(name);
    await user.type(name, "Mine");
    await screen.findByRole("combobox", { name: "Folder" });
    await user.click(screen.getByRole("button", { name: "Save rule" }));
    expect(await screen.findByText("That folder is gone.")).toBeInTheDocument();
    expect(screen.getByText("Add at least one condition.")).toBeInTheDocument();
    const folder = screen.getByRole("combobox", { name: "Folder" });
    expect(folder).toBeInvalid();
    await waitFor(() => expect(folder).toHaveFocus());

    // One error is said once, at its field.
    answer = () =>
      problem("validation_failed", 422, {
        detail: "Too long.",
        errors: [{ location: "body.values.server", code: "invalid", detail: "Too long." }],
      });
    await user.click(screen.getByRole("button", { name: "Save rule" }));
    expect(await screen.findAllByText("Too long.")).toHaveLength(1);

    answer = () => problem("precondition_failed", 412);
    await user.click(screen.getByRole("button", { name: "Save rule" }));
    const reload = await screen.findByRole("button", { name: /reload/i });
    expect(name).toHaveValue("Mine");
    stored = tagged({ ...anime, name: "Theirs", values: { server: "a" } }, "2");
    await user.click(reload);
    await waitFor(() => expect(name).toHaveValue("Theirs"));
    expect(await screen.findByRole("combobox", { name: "Server" })).toHaveTextContent("Server A");

    answer = () => tagged(anime, "3");
    await user.click(screen.getByRole("button", { name: "Save rule" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(server.sent(`PUT ${RULES}/1`).at(-1)).toMatchObject({
      name: "Theirs",
      values: { server: "a" },
    });
  });

  it("keeps a saved choice nobody could make now", async () => {
    const { server, user } = open({
      [`POST ${RULES}/form`]: () => {
        const [chooser, folder] = servers("b");
        const options = chooser!.options!.map((one) => ({ ...one, disabled_reason: "Offline" }));
        const fields = [{ ...chooser!, default: undefined, options }, folder];
        return json({ form: { title: "", submit_label: "", fields } });
      },
      [`PUT ${RULES}/1`]: () => tagged(anime, "2"),
    });
    await user.click(await screen.findByRole("button", { name: /^Anime/ }));
    await user.type(await screen.findByLabelText("Name"), " films");
    expect(await screen.findByRole("combobox", { name: "Server" })).toHaveTextContent("Server B");
    await user.click(screen.getByRole("button", { name: "Save rule" }));
    await waitFor(() =>
      expect(server.sent(`PUT ${RULES}/1`)).toEqual([
        expect.objectContaining({ name: "Anime films", values: anime.values }),
      ]),
    );
  });

  it("offers to ask again when the plugin does not answer, and cannot save until it does", async () => {
    let up = false;
    const { user } = open({
      [`POST ${RULES}/form`]: (body) =>
        up
          ? form(body)
          : problem("dependency_unavailable", 503, { detail: "The plugin did not answer." }),
    });
    await user.click(await screen.findByRole("button", { name: /^Anime/ }));
    expect(await screen.findByText("The plugin did not answer.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save rule" })).toBeDisabled();
    up = true;
    await user.click(screen.getByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("combobox", { name: "Server" })).toHaveTextContent("Server B");
    expect(screen.getByRole("button", { name: "Save rule" })).toBeEnabled();
  });

  it("turns a rule off as it is stored, not as the list remembers it", async () => {
    const { server, user } = open({
      [`GET ${RULES}/1`]: () => tagged({ ...anime, name: "Renamed" }, "7"),
      [`PUT ${RULES}/1`]: () => tagged(anime, "8"),
    });
    await user.click(await screen.findByRole("switch", { name: "Anime enabled" }));
    await waitFor(() =>
      expect(server.sent(`PUT ${RULES}/1`)).toEqual([
        {
          name: "Renamed",
          enabled: false,
          conditions: anime.conditions,
          values: anime.values,
        },
      ]),
    );
  });

  it("moves a rule with the menu, and puts it back when that is refused", async () => {
    const { server, user } = open({
      [`POST ${RULES}/order`]: () => problem("conflict", 409, { detail: "The rules changed." }),
    });
    const names = () => screen.getAllByRole("switch").map((one) => one.getAttribute("aria-label"));
    await user.click(await screen.findByRole("button", { name: "More actions for Old" }));
    await user.click(await screen.findByRole("menuitem", { name: "Move up" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("The rules changed."));
    expect(server.sent(`POST ${RULES}/order`)).toEqual([{ media_type: "movie", ids: ["2", "1"] }]);
    expect(names()).toEqual(["Anime enabled", "Old enabled"]);
  });

  it("asks before it deletes a rule, and says why it could not", async () => {
    const { server, user } = open({
      [`DELETE ${RULES}/2`]: () => problem("conflict", 409, { detail: "Not now." }),
    });
    await user.click(await screen.findByRole("button", { name: "More actions for Old" }));
    await user.click(await screen.findByRole("menuitem", { name: "Delete" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Delete Old?" });
    expect(server.sent(`DELETE ${RULES}/2`)).toEqual([]);
    await user.click(within(dialog).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("Not now."));
    expect(server.sent(`DELETE ${RULES}/2`)).toHaveLength(1);
  });

  it("offers a type of the plugin's own only the conditions it can have", async () => {
    const { user } = open();
    await user.click(await screen.findByRole("tab", { name: "Audiobooks" }));
    // Its titles cannot be searched here, so there is nothing to try.
    expect(screen.queryByRole("heading", { name: "Try a title" })).toBeNull();
    await user.click(screen.getByRole("button", { name: "Add rule" }));
    fireEvent.keyDown(await screen.findByRole("button", { name: "Add condition" }), {
      key: "Enter",
    });
    expect((await screen.findAllByRole("menuitem")).map((item) => item.textContent)).toEqual([
      "Release year",
      "Requested by",
    ]);
  });

  it("says which rules a title matches, why others do not, and what it would get", async () => {
    const { server, user } = open({
      "GET /admin/request-routes/titles": () =>
        json({ items: [{ tmdb_id: 129, title: "A Film", year: 2001 }] }),
      [`POST ${RULES}/preview`]: () =>
        json({
          described: true,
          facts: {
            anime: true,
            year: 2001,
            genre_ids: [],
            keyword_ids: [],
            network_ids: [],
            company_ids: [],
            origin_countries: [],
          },
          rules: [
            { rule_id: "1", name: "Anime", enabled: true, unmet_conditions: [] },
            { rule_id: "2", name: "Old", enabled: true, unmet_conditions: ["year_to"] },
          ],
          outcomes: [
            { label: "Standard", detail: "Second server", rule_id: "1" },
            { label: "4K", detail: "Main server" },
          ],
        }),
    });
    await user.type(await screen.findByRole("searchbox", { name: "Search movies" }), "film");
    await user.click(await screen.findByRole("button", { name: /^A Film/ }));
    expect(await screen.findByText(/Second server \(rule 1, Anime\)/)).toBeInTheDocument();
    expect(screen.getByText(/Main server$/)).toBeInTheDocument();
    expect(screen.getByText("1. Anime — matches")).toBeInTheDocument();
    expect(screen.getByText(/^2\. Old — doesn't match: year is 2001/)).toBeInTheDocument();
    expect(server.sent(`POST ${RULES}/preview`)).toEqual([{ media_type: "movie", tmdb_id: 129 }]);
  });
});
