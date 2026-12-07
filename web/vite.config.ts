import { fileURLToPath } from "node:url";
import { defineConfig } from "vite";
import { mockAPI } from "./mock/plugin.ts";

export default defineConfig(({ command, mode }) => {
  const webRoot = fileURLToPath(new URL(".", import.meta.url));
  if (command === "serve") {
    return {
      root: webRoot,
      appType: "mpa",
      plugins: [mockAPI(new URL("./mock/", import.meta.url))],
    };
  }

  if (mode !== "v" && mode !== "s") {
    throw new Error("Select the v or s build mode.");
  }

  return {
    root: fileURLToPath(new URL(`./${mode}/`, import.meta.url)),
    base: `/${mode}/`,
    build: {
      outDir: fileURLToPath(new URL(`../internal/platform/miniapp/static/dist/${mode}/`, import.meta.url)),
      emptyOutDir: true,
      target: ["chrome111", "edge111", "firefox114", "safari15", "ios15"],
    },
  };
});
