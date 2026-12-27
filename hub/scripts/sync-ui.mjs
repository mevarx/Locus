import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const hubRoot = path.resolve(here, "..");
const srcDir = path.resolve(hubRoot, "..", "daemon", "internal", "webui", "static");
const dstDir = path.resolve(hubRoot, "public");

fs.rmSync(dstDir, { recursive: true, force: true });
fs.mkdirSync(dstDir, { recursive: true });

for (const entry of fs.readdirSync(srcDir, { withFileTypes: true })) {
  if (!entry.isFile()) continue;
  const from = path.join(srcDir, entry.name);
  const to = path.join(dstDir, entry.name);
  fs.copyFileSync(from, to);
}

// Inject hub-boot.js (ES module) before app.js and hub.css after styles.css
// ONLY inside the generated hub/public/index.html — daemon/internal/webui/static/ stays untouched.
const indexPath = path.join(dstDir, "index.html");
let html = fs.readFileSync(indexPath, "utf8");
html = html.replace(
  '<link rel="stylesheet" href="/styles.css">',
  '<link rel="stylesheet" href="/styles.css">\n  <link rel="stylesheet" href="/hub.css">'
);
html = html.replace(
  '<script type="module" src="/app.js"></script>',
  '<script type="module" src="/hub-boot.js"></script>'
);
fs.writeFileSync(indexPath, html, "utf8");

// Copy Hub-specific stylesheet into public/
fs.copyFileSync(path.join(hubRoot, "src", "client", "hub.css"), path.join(dstDir, "hub.css"));

console.log(`Synced shared Web UI -> ${dstDir}`);
