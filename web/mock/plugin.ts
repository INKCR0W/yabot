import { readFile } from "node:fs/promises";
import type { Plugin } from "vite";

// delay holds the response back, in milliseconds.
type Fixture = { status: number; body: unknown; delay?: number };

const scenarioCookie = "yabot_mock";
const scenarioName = /^[a-z0-9][a-z0-9_-]*$/i;

// Position in each fixture sequence, kept for the life of the dev server.
const served = new Map<string, number>();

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
  const fixture = JSON.parse(contents) as Fixture | Fixture[];
  if (!Array.isArray(fixture)) {
    return fixture;
  }
  const key = file.href;
  const index = served.get(key) ?? 0;
  served.set(key, index + 1);
  return fixture[Math.min(index, fixture.length - 1)];
}

function resetSequences(directory: URL) {
  for (const key of served.keys()) {
    if (key.startsWith(directory.href)) {
      served.delete(key);
    }
  }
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
            if (!isAPI && value) {
              resetSequences(new URL(`${value}/`, mockRoot));
            }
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
              const route = segments.join("/");
              const variant = ["status", "kind", "search", "after", "before"].flatMap((name) => {
                const value = url.searchParams.get(name);
                return value !== null && /^-?[\w.]+$/.test(value) ? [`.${name}-${value}`] : [];
              }).join("");
              if (method === "GET" && variant) {
                fixture = await readFixture(directory, `${route}/GET${variant}.json`);
              }
              fixture ??= await readFixture(directory, `${route}/${method}.json`);
            }
            fixture ??= await readFixture(directory, "_default.json");
          }

          if (fixture?.delay) {
            await new Promise((resolve) => setTimeout(resolve, fixture.delay));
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
