// Keeps the engine on Mediabunny's public API. In a file that imports
// `mediabunny`, it flags:
// - reading a `_` member (`source._orchestrator`, `source["_read"]`, ``source[`_read`]``);
// - destructuring a `_` member (`const { _read } = source`);
// - declaring a `_` member in a class, interface or type literal;
// - casting a binding imported from `mediabunny`, or a member of a namespace import of it
//   (`UrlSource as unknown as T`, `mb.UrlSource as unknown as T`).
//
// In any file, it flags a dynamic import of a `mediabunny/` subpath
// (`import("mediabunny/src/source")`). Static subpath imports are `no-restricted-imports` in
// eslint.config.js. A file that does not import `mediabunny` is otherwise never checked, so its
// own `_` members stay free.
//
// Known limit: a computed key through a variable (`source[key]`) is not reported.

/** The string a literal or an expressionless template literal spells, or null. */
function staticString(node) {
  if (node.type === "Literal" && typeof node.value === "string") return node.value;
  if (node.type === "TemplateLiteral" && node.expressions.length === 0) {
    return node.quasis[0].value.cooked;
  }
  return null;
}

/** The name a property key spells, or null for a computed or non-string key. */
function keyName(key, computed) {
  if (!computed && key.type === "Identifier") return key.name;
  return staticString(key);
}

const isPrivate = (name) => name !== null && name.startsWith("_");

export default {
  meta: {
    type: "problem",
    docs: {
      description: "Use only the public API of mediabunny: no `_` members, no casts of its exports",
    },
    messages: {
      privateMember:
        "`{{name}}` is a private member of a mediabunny object. Use its public API (CustomSource, Input).",
      privateDeclaration:
        "`{{name}}` declares a `_` member here, which names a mediabunny private member. Use the public API.",
      castBinding:
        "Casting `{{name}}` from mediabunny reaches its private members. Use the public API.",
      subpathImport:
        "`{{name}}` is a mediabunny subpath, which reaches its private modules. Import `mediabunny`.",
    },
    schema: [],
  },
  create(context) {
    const { sourceCode } = context;
    let importsMediabunny = false;

    // The import definitions `identifier` resolves to when they come from `mediabunny`.
    function mediabunnyDefs(identifier) {
      for (let scope = sourceCode.getScope(identifier); scope; scope = scope.upper) {
        const variable = scope.set.get(identifier.name);
        if (!variable) continue;
        return variable.defs.filter(
          (def) => def.type === "ImportBinding" && def.parent.source.value === "mediabunny",
        );
      }
      return [];
    }

    // True when `identifier` resolves to a binding imported from `mediabunny`.
    const isMediabunnyBinding = (identifier) => mediabunnyDefs(identifier).length > 0;

    // True for `ns.Export` where `ns` is a namespace import of `mediabunny`.
    function isNamespaceMember(node) {
      return (
        node.type === "MemberExpression" &&
        node.object.type === "Identifier" &&
        mediabunnyDefs(node.object).some((def) => def.node.type === "ImportNamespaceSpecifier")
      );
    }

    function checkAccess(node) {
      const name = keyName(node.property, node.computed);
      if (isPrivate(name))
        context.report({ node: node.property, messageId: "privateMember", data: { name } });
    }

    // A destructured key names the member it reads, as `source._read` does.
    function checkDestructuring(node) {
      const name = keyName(node.key, node.computed);
      if (isPrivate(name))
        context.report({ node: node.key, messageId: "privateMember", data: { name } });
    }

    function checkDeclaration(node) {
      const name = keyName(node.key, node.computed);
      if (isPrivate(name))
        context.report({ node: node.key, messageId: "privateDeclaration", data: { name } });
    }

    function checkCast(node) {
      const { expression } = node;
      if (expression.type === "Identifier" && isMediabunnyBinding(expression)) {
        context.report({ node, messageId: "castBinding", data: { name: expression.name } });
      } else if (isNamespaceMember(expression)) {
        const name = sourceCode.getText(expression);
        context.report({ node, messageId: "castBinding", data: { name } });
      }
    }

    function checkImport(node) {
      const name = staticString(node.source);
      if (name !== null && name.startsWith("mediabunny/")) {
        context.report({ node: node.source, messageId: "subpathImport", data: { name } });
      }
    }

    return {
      Program(node) {
        importsMediabunny = node.body.some(
          (statement) =>
            statement.type === "ImportDeclaration" && statement.source.value === "mediabunny",
        );
      },
      ImportExpression: checkImport,
      MemberExpression(node) {
        if (importsMediabunny) checkAccess(node);
      },
      "ObjectPattern > Property"(node) {
        if (importsMediabunny) checkDestructuring(node);
      },
      "PropertyDefinition, AccessorProperty, MethodDefinition, TSAbstractPropertyDefinition, TSAbstractMethodDefinition, TSPropertySignature, TSMethodSignature"(
        node,
      ) {
        if (importsMediabunny) checkDeclaration(node);
      },
      "TSAsExpression, TSTypeAssertion"(node) {
        if (importsMediabunny) checkCast(node);
      },
    };
  },
};
