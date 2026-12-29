// Runs ESLint or Prettier with a cache under node_modules/.cache, so a repeat run
// checks only the files that changed.
//
// The tools miss some edits to local rules, plugins and ignore files, so the cache is
// named after a hash of those inputs. Keep them in line with ESLINT_CACHE_ID and
// PRETTIER_CACHE_ID in .github/workflows/trusted-linux-ci.yml. Arguments that include a
// cache flag, as CI's do, are used as given.
//
// Usage: node scripts/cached-check.mjs <eslint|prettier> [arguments...]
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, globSync, readFileSync, statSync } from "node:fs";
import { availableParallelism } from "node:os";

// What is installed, which can lag behind pnpm-lock.yaml.
const INSTALLED = "node_modules/.pnpm/lock.yaml";
const INPUTS = {
  eslint: [
    INSTALLED,
    "pnpm-lock.yaml",
    "eslint.config.*",
    "eslint-rules/**",
    "eslint-suppressions.json",
  ],
  prettier: [
    INSTALLED,
    "pnpm-lock.yaml",
    ".prettierrc*",
    ".prettierignore",
    "prettier.config.*",
    "tailwind.config.*",
  ],
};
// Each ESLint worker needs over 1 GB, so leave room for other work on the machine.
const MAX_ESLINT_WORKERS = 4;

function cacheId(tool) {
  const hash = createHash("sha256");
  for (const file of globSync(INPUTS[tool]).sort()) {
    if (!statSync(file).isFile()) continue;
    hash.update(`${file}\0`).update(readFileSync(file)).update("\0");
  }
  return hash.digest("hex").slice(0, 16);
}

const [tool, ...args] = process.argv.slice(2);
if (!Object.hasOwn(INPUTS, tool ?? "")) {
  console.error("usage: node scripts/cached-check.mjs <eslint|prettier> [arguments...]");
  process.exit(2);
}
if (!args.some((arg) => arg.startsWith("--cache") || arg === "--no-cache")) {
  const location = `node_modules/.cache/silo-${tool}/${cacheId(tool)}`;
  args.push("--cache", "--cache-strategy", "content", "--cache-location", location);
  const workers = Math.min(MAX_ESLINT_WORKERS, Math.floor(availableParallelism() / 2));
  const workersSet = args.some((arg) => arg.startsWith("--concurrency"));
  // Workers pay off only while filling the cache; ESLint warns about them after that.
  if (tool === "eslint" && workers > 1 && !workersSet && !existsSync(location)) {
    args.push("--concurrency", String(workers));
  }
}
const result = spawnSync(tool, args, { stdio: "inherit", shell: process.platform === "win32" });
if (result.error) console.error(`Failed to run ${tool}: ${result.error.message}`);
process.exit(result.status ?? 1);
