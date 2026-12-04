// The oracle files, alone and without test.projects, for the gap check
// (oracle-gaps --config vitest.oracle.config.ts). The main suite also runs
// them through vite.config.ts.
import { defineConfig, mergeConfig, type UserConfig } from "vite";
import viteConfig from "./vite.config";

export default defineConfig((env) => {
  const base = (typeof viteConfig === "function" ? viteConfig(env) : viteConfig) as UserConfig;
  const { test } = base as UserConfig & { test: Record<string, unknown> };
  const { projects: _projects, ...shared } = test;
  return mergeConfig(
    { ...base, test: undefined },
    { test: { ...shared, pool: "threads", include: ["src/**/*.oracle.test.ts"] } },
  );
});
