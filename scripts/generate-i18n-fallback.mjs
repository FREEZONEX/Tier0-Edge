import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { fallbackKeys, languageFiles } from "../frontend/apps/web/scripts/i18n-fallback-keys.mjs";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

for (const { backend, frontend } of languageFiles) {
  const source = `backend/etc/i18n/${backend}`;
  const target = `frontend/apps/web/src/locale/${frontend}`;
  const sourcePath = path.join(root, source);
  const targetPath = path.join(root, target);
  const messages = JSON.parse(fs.readFileSync(sourcePath, "utf8"));
  const missing = fallbackKeys.filter((key) => !(key in messages));
  if (missing.length > 0) {
    throw new Error(
      `${source} is missing fallback keys: ${missing.join(", ")}`,
    );
  }

  const fallbackMessages = Object.fromEntries(
    fallbackKeys.map((key) => [key, messages[key]]),
  );
  fs.writeFileSync(
    targetPath,
    `${JSON.stringify(fallbackMessages, null, 2)}\n`,
    "utf8",
  );
  console.log(`generated ${target} with ${fallbackKeys.length} keys`);
}
