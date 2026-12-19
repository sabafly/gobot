import http from "node:http";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import AxeBuilder from "@axe-core/playwright";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const PUBLIC_DIR = path.resolve(__dirname, "..", "public");

const MIME_TYPES = {
  ".html": "text/html; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".js": "application/javascript; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".xml": "application/xml; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".webp": "image/webp",
  ".ico": "image/x-icon",
  ".woff": "font/woff",
  ".woff2": "font/woff2",
  ".txt": "text/plain; charset=utf-8",
};

function startStaticServer(rootDir) {
  const server = http.createServer((req, res) => {
    const reqUrl = new URL(req.url || "/", "http://127.0.0.1");
    let pathname = decodeURIComponent(reqUrl.pathname);
    if (pathname.endsWith("/")) {
      pathname += "index.html";
    }
    const candidate = path.resolve(rootDir, "." + pathname);
    if (!candidate.startsWith(rootDir)) {
      res.writeHead(403);
      res.end("Forbidden");
      return;
    }

    let filePath = candidate;
    if (fs.existsSync(filePath) && fs.statSync(filePath).isDirectory()) {
      filePath = path.join(filePath, "index.html");
    }

    if (!fs.existsSync(filePath)) {
      res.writeHead(404);
      res.end("Not Found");
      return;
    }

    const ext = path.extname(filePath).toLowerCase();
    res.writeHead(200, { "Content-Type": MIME_TYPES[ext] || "application/octet-stream" });
    fs.createReadStream(filePath).pipe(res);
  });

  return new Promise((resolve, reject) => {
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const address = server.address();
      resolve({ server, baseUrl: `http://127.0.0.1:${address.port}` });
    });
  });
}

function extractLocs(xml) {
  const locs = [];
  const regex = /<loc>([^<]+)<\/loc>/g;
  let match;
  while ((match = regex.exec(xml)) !== null) {
    locs.push(match[1].trim());
  }
  return locs;
}

function collectRoutesFromSitemap(rootDir, sitemapRelPath = "/sitemap.xml", visited = new Set()) {
  const normalized = sitemapRelPath.replace(/^\/+/, "");
  if (visited.has(normalized)) {
    return [];
  }
  visited.add(normalized);

  const filePath = path.join(rootDir, normalized);
  if (!fs.existsSync(filePath)) {
    throw new Error(`Sitemap file not found: ${filePath}`);
  }

  const xml = fs.readFileSync(filePath, "utf8");
  const locs = extractLocs(xml);

  if (xml.includes("<sitemapindex")) {
    const routes = [];
    for (const loc of locs) {
      const childPath = new URL(loc, "http://127.0.0.1").pathname;
      routes.push(...collectRoutesFromSitemap(rootDir, childPath, visited));
    }
    return routes;
  }

  return locs.map((loc) => new URL(loc, "http://127.0.0.1").pathname);
}

async function main() {
  if (!fs.existsSync(PUBLIC_DIR)) {
    throw new Error(`Built Hugo site not found at ${PUBLIC_DIR}. Run hugo before running this check.`);
  }

  const routes = [...new Set(collectRoutesFromSitemap(PUBLIC_DIR))].sort();
  if (routes.length === 0) {
    throw new Error("No routes discovered in sitemap.xml");
  }

  console.log(`Auditing ${routes.length} sitemap routes in light and dark themes...`);

  const { server, baseUrl } = await startStaticServer(PUBLIC_DIR);
  const launchOptions = { headless: true };
  if (process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH) {
    launchOptions.executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH;
  }

  const browser = await chromium.launch(launchOptions);
  const failures = [];
  const themes = ["light", "dark"];
  const concurrency = Math.max(1, Number(process.env.CONTRAST_CONCURRENCY) || 4);

  try {
    for (const theme of themes) {
      const context = await browser.newContext({
        colorScheme: theme,
        viewport: { width: 1280, height: 800 },
      });
      await context.addInitScript((t) => {
        window.localStorage.setItem("color-theme", t);
      }, theme);

      let nextIndex = 0;
      const workerCount = Math.min(concurrency, routes.length);
      const workers = Array.from({ length: workerCount }, async () => {
        const page = await context.newPage();
        while (nextIndex < routes.length) {
          const route = routes[nextIndex++];
          const url = `${baseUrl}${route}`;
          const response = await page.goto(url, { waitUntil: "load" });
          if (!response || response.status() >= 400) {
            failures.push({
              route,
              theme,
              error: `HTTP ${response ? response.status() : "no response"}`,
            });
            continue;
          }

          await page.evaluate((t) => {
            document.documentElement.classList.toggle("dark", t === "dark");
            document.documentElement.dataset.theme = t;
          }, theme);

          const results = await new AxeBuilder({ page })
            .withTags(["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"])
            .withRules(["color-contrast"])
            .analyze();

          const contrastViolations = results.violations.filter((v) => v.id === "color-contrast");
          if (contrastViolations.length > 0) {
            for (const violation of contrastViolations) {
              for (const node of violation.nodes) {
                failures.push({
                  route,
                  theme,
                  target: node.target.join(" "),
                  summary: node.failureSummary,
                });
              }
            }
          }
        }
        await page.close();
      });

      await Promise.all(workers);
      await context.close();
    }
  } finally {
    await browser.close();
    await new Promise((resolve) => server.close(resolve));
  }

  const totalChecks = routes.length * themes.length;
  if (failures.length > 0) {
    console.error(`\nFound ${failures.length} contrast failure(s) across ${totalChecks} route-theme evaluations:\n`);
    for (const f of failures) {
      if (f.error) {
        console.error(`- [${f.theme}] ${f.route}: ${f.error}`);
      } else {
        console.error(`- [${f.theme}] ${f.route} (${f.target}):\n  ${f.summary}`);
      }
    }
    process.exit(1);
  }

  console.log(`PASS: 0 color-contrast violations across ${totalChecks} route-theme evaluations (${routes.length} routes x ${themes.length} themes).`);
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
