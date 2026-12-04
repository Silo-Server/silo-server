import { RuleTester } from "eslint";
import tseslint from "typescript-eslint";
import { afterAll, describe, it } from "vitest";

import rule from "./no-mediabunny-internals.js";

RuleTester.afterAll = afterAll;
RuleTester.describe = describe;
RuleTester.it = it;

const tester = new RuleTester({ languageOptions: { parser: tseslint.parser } });

const IMPORT = `import { UrlSource } from "mediabunny";\n`;
const bad = (body, messageId, count = 1) => ({
  code: IMPORT + body,
  errors: Array.from({ length: count }, () => ({ messageId })),
});

tester.run("no-mediabunny-internals", rule, {
  valid: [
    // A file that does not import `mediabunny` may use `_` members.
    `class A { _x = 1; read() { return this._x; } }`,
    `import { a } from "other"; a._x; a["_y"];`,
    // Public API only.
    `import { CustomSource } from "mediabunny";
     const source = new CustomSource({ getSize: () => 0, read: () => null });
     input.dispose();`,
    // A `_` name that is not a member access or declaration.
    `import { CustomSource } from "mediabunny";
     function f(_x: number) { const _y = _x; return _y; }`,
    // Casts that do not start from a Mediabunny binding.
    `import { CustomSource } from "mediabunny"; const n = value as unknown as number;`,
    `import { UrlSource } from "mediabunny"; function f(UrlSource: unknown) { return UrlSource as number; }`,
    // A member of a namespace import that is shadowed, or of another module.
    `import * as mb from "mediabunny"; function f(mb: { size: unknown }) { return mb.size as number; }`,
    `import * as mb from "mediabunny"; import * as other from "other"; const n = other.size as number;`,
    // A template-literal key with an expression is dynamic, and one without an underscore is public.
    "import { UrlSource } from \"mediabunny\"; const key = 'a'; x[`_${key}`]; x[`read`];",
    // The public root, and a module whose name only ends in `mediabunny/...`.
    `import { UrlSource } from "mediabunny"; const root = import("mediabunny"); const other = import("other/mediabunny/src");`,
    // Destructuring a public member, or binding a public member to a `_` name.
    `import { CustomSource } from "mediabunny"; const { read, size: _size } = source;`,
    // A file that does not import `mediabunny` may destructure `_` members.
    `const { _read } = source;`,
  ],
  invalid: [
    bad(`source._orchestrator;`, "privateMember"),
    bad(`this._orchestrator.read();`, "privateMember"),
    bad(`source?._read(0, 1);`, "privateMember"),
    bad(`source["_read"];`, "privateMember"),
    {
      code: `import type { Source } from "mediabunny"; (source as Source)._read;`,
      errors: [{ messageId: "privateMember" }],
    },
    bad(
      `interface Internals { _orchestrator: object; _dispatch(): void; ok: number }`,
      "privateDeclaration",
      2,
    ),
    bad(`type Internals = { _url: string };`, "privateDeclaration"),
    bad(`class Sub extends UrlSource { _x = 1; _run() {} }`, "privateDeclaration", 2),
    bad(`const Internal = UrlSource as unknown as new () => object;`, "castBinding"),
    bad(`const Internal = <new () => object>UrlSource;`, "castBinding"),
    {
      code: `import * as mb from "mediabunny"; const Internal = mb.UrlSource as unknown as new () => object;`,
      errors: [{ messageId: "castBinding" }],
    },
    bad("source[`_read`];", "privateMember"),
    bad(`const { _read } = source;`, "privateMember"),
    bad(`const { _read: read, _dispatch = noop } = source;`, "privateMember", 2),
    bad(`const { ["_read"]: read } = source;`, "privateMember"),
    bad(`function f({ inner: { _read } }: { inner: object }) { return _read; }`, "privateMember"),
    {
      // A dynamic import is reported in a file that has no static import of `mediabunny` too.
      code: `const source = await import("mediabunny/src/source");`,
      errors: [{ messageId: "subpathImport" }],
    },
  ],
});
