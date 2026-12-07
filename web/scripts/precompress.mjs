import { readdir, readFile, writeFile } from "node:fs/promises";
import { extname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { brotliCompressSync, constants, gzipSync } from "node:zlib";
import { assertVerifyBudget } from "./budget.mjs";

const dist = new URL("../../internal/platform/miniapp/static/dist/", import.meta.url);
const extensions = new Set([".html", ".js", ".css"]);
const verifySizes = [];

for (const page of ["v", "s"]) {
  const root = new URL(`${page}/`, dist);
  const assets = fileURLToPath(new URL("assets", root));
  const files = await readdir(root, { recursive: true, withFileTypes: true });
  for (const entry of files) {
    const extension = extname(entry.name);
    if (!entry.isFile() || !extensions.has(extension)) {
      continue;
    }
    const file = join(entry.parentPath, entry.name);
    const contents = await readFile(file);
    const brotli = brotliCompressSync(contents, {
      params: { [constants.BROTLI_PARAM_QUALITY]: 11 },
    });
    if (page === "v" && extension === ".js" && entry.parentPath === assets) {
      verifySizes.push(brotli.length);
    }
    await Promise.all([
      writeFile(`${file}.br`, brotli),
      writeFile(`${file}.gz`, gzipSync(contents, { level: 9 })),
    ]);
  }
}

const total = assertVerifyBudget(verifySizes);
process.stdout.write(`Verify JS: ${total} bytes Brotli.\n`);
