// The browser part of dev/screens-anco.sh: signs in and captures each page
// and state into SHOTS_OUT. Usage: node dev/screens-anco.mjs part1|refused|nogo
import { createRequire } from "node:module";
const require = createRequire(import.meta.url);
const { chromium } = require("playwright");

const BASE = process.env.SHOTS_BASE;
const OUT = process.env.SHOTS_OUT;
const MIG = process.env.SHOTS_MIG;
const DRAFT = process.env.SHOTS_DRAFT;
const OBJS = process.env.SHOTS_OBJS;
const part = process.argv[2];

const browser = await chromium.launch();
const ctx = await browser.newContext({ ignoreHTTPSErrors: true, viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2 });
const page = await ctx.newPage();
const shot = async (name, opts = {}) => {
  await page.waitForTimeout(800);
  await page.screenshot({ path: `${OUT}/${name}.png`, fullPage: opts.full ?? false, ...(opts.clip ? { clip: opts.clip } : {}) });
  console.log(`  ${name}.png`);
};
const safe = async (name, f) => {
  try { await f(); } catch (e) { console.log(`  ${name}: ${String(e).split("\n")[0]}`); }
};

await page.goto(`${BASE}/login`);
await page.getByLabel("Username").fill("admin");
await page.getByLabel("Password").fill(process.env.SHOTS_PASSWORD);
await page.getByRole("button", { name: "Sign in" }).click();
await page.getByRole("heading", { name: "Home" }).waitFor();

if (part === "part1") {
  await safe("01-object-picker", async () => {
    await page.goto(`${BASE}/migrations/${OBJS}/setup?step=3`);
    await page.getByRole("button", { name: "Choose objects of shop" }).click();
    const dlg = page.getByRole("dialog", { name: "Objects of shop" });
    await dlg.getByLabel("Everything except the objects ticked").check();
    await dlg.getByLabel("Filter objects").waitFor();
    await shot("01-object-picker");
    await dlg.getByLabel("Filter objects").fill("Customer");
    await dlg.getByRole("checkbox", { name: /^Table .*CustomerOrders/ }).first().check();
    await shot("02-object-picker-filtered");
    await dlg.getByRole("button", { name: "Save selection" }).click();
    await page.waitForTimeout(1500);
    await shot("03-object-picker-dependents", { full: true });
  });
  await safe("04-preflight-pooler", async () => {
    await page.goto(`${BASE}/migrations/${DRAFT}/preflight`);
    await page.getByText(/pooler|pgBouncer|bouncer/i).first().waitFor({ timeout: 20000 });
    await shot("04-preflight-pooler", { full: true });
  });
  await safe("05-preflight-warnings", async () => {
    await page.goto(`${BASE}/migrations/${MIG}/preflight`);
    await page.getByText(/REPLICA IDENTITY FULL have no index/).first().waitFor({ timeout: 20000 });
    await shot("05-preflight-warnings", { full: true });
  });
  await safe("06-databases", async () => {
    await page.goto(`${BASE}/migrations/${MIG}`);
    await page.locator("table[aria-label='Databases']").waitFor();
    await shot("06-databases-one-failed", { full: true });
  });
  await safe("07-object-status", async () => {
    await page.goto(`${BASE}/migrations/${MIG}/databases/shop`);
    await page.locator("table[aria-label='Objects of shop']").waitFor({ timeout: 30000 });
    await page.locator("table[aria-label='Objects of shop']").scrollIntoViewIfNeeded();
    await shot("07-object-status", { full: true });
  });
  await safe("08-archive-failed", async () => {
    await page.goto(`${BASE}/migrations/${MIG}/databases/archive`);
    await page.getByRole("button", { name: "Exclude from this migration" }).click();
    await page.getByRole("dialog", { name: "Exclude archive from this migration" }).waitFor();
    await shot("08-exclude-failed-database");
  });
}

if (part === "refused") {
  await safe("09-cutover-pgcron", async () => {
    await page.goto(`${BASE}/migrations/${MIG}/cutover`);
    await page.getByText(/pg_cron jobs active/).first().waitFor({ timeout: 20000 });
    await shot("09-cutover-refused-pg-cron", { full: true });
  });
}

if (part === "nogo") {
  await safe("10-verification", async () => {
    await page.goto(`${BASE}/migrations/${MIG}/verification`);
    await page.getByText(/NO-GO/).first().waitFor({ timeout: 30000 });
    await shot("10-verification-no-go", { full: true });
  });
  await safe("11-events", async () => {
    await page.goto(`${BASE}/migrations/${MIG}/events`);
    await page.waitForTimeout(2000);
    await shot("11-events", { full: true });
  });
  await safe("12-report", async () => {
    await page.goto(`${BASE}/migrations/${MIG}/report`);
    await page.waitForTimeout(3000);
    await shot("12-report", { full: true });
  });
}
await browser.close();
