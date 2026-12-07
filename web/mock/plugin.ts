import { readFile } from "node:fs/promises";
import type { Plugin } from "vite";

type Fixture = { status: number; body: unknown };

const scenarioCookie = "yabot_mock";
const scenarioName = /^[a-z0-9][a-z0-9_-]*$/i;

async function readFixture(directory: URL, name: string): Promise<Fixture | undefined> {
  const file = new URL(name, directory);
  let contents: string;
  try {
    contents = await readFile(file, "utf8");
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") {
      return undefined;
    }
    throw error;
  }
  return JSON.parse(contents) as Fixture;
}

export function mockAPI(mockRoot: URL): Plugin {
  return {
    name: "yabot-mock-api",
    apply: "serve",
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        try {
          const url = new URL(req.url ?? "/", "http://localhost");
          const prefix = "/api/v1/";
          const isAPI = url.pathname.startsWith(prefix);
          const selected = url.searchParams.get("mock");
          if ((isAPI || /^\/(v|s)\//.test(url.pathname)) && selected !== null) {
            const value = scenarioName.test(selected) ? selected : "";
            res.setHeader("Set-Cookie", `${scenarioCookie}=${value}; Path=/; HttpOnly; SameSite=Lax`);
          }
          if (!isAPI) {
            if (url.pathname === "/s/privacy") {
              req.url = `/s/index.html${url.search}`;
            }
            next();
            return;
          }

          const cookie = req.headers.cookie?.split(";").map((part) => part.trim())
            .find((part) => part.startsWith(`${scenarioCookie}=`));
          const scenario = selected ?? cookie?.slice(scenarioCookie.length + 1) ?? "";
          const method = req.method ?? "";
          let fixture: Fixture | undefined;
          if (scenarioName.test(scenario)) {
            const directory = new URL(`${scenario}/`, mockRoot);
            const segments = url.pathname.slice(prefix.length).split("/").map(decodeURIComponent);
            if (segments.every((segment) => /^[\w@-]+$/.test(segment)) && /^[A-Z]+$/.test(method)) {
              fixture = await readFixture(directory, `${segments.join("/")}/${method}.json`);
            }
            fixture ??= await readFixture(directory, "_default.json");
          }

          res.statusCode = fixture?.status ?? 404;
          res.setHeader("Content-Type", "application/json; charset=utf-8");
          res.setHeader("Cache-Control", "no-store");
          res.end(JSON.stringify(fixture ? fixture.body : {
            error: { code: "not_found", message: "No mock response is configured for this request." },
          }));
        } catch (error) {
          next(error);
        }
      });
    },
  };
}
