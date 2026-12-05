import { defineConfig, devices } from "@playwright/test";

const port = process.env.P4U_ADMIN_E2E_PORT ?? "4173";
if (!/^[1-9][0-9]{3,4}$/.test(port) || Number(port) < 1024 || Number(port) > 65535) throw new Error("Use a valid local Admin acceptance port.");

export default defineConfig({
  testDir: "./e2e",
  fullyParallel: true,
  forbidOnly: Boolean(process.env.CI),
  retries: process.env.CI ? 2 : 0,
  reporter: [["list"], ["html", {open: "never"}]],
  use: {
    baseURL: `http://127.0.0.1:${port}`,
    trace: "retain-on-failure",
    screenshot: "only-on-failure",
  },
  projects: [
    {name: "desktop-chromium", use: {...devices["Desktop Chrome"], viewport: {width: 1366, height: 768}}},
    {name: "mobile-chromium", use: {...devices["Pixel 7"]}},
  ],
  webServer: {
    command: `npm run dev -- --port ${port} --strictPort`,
    url: `http://127.0.0.1:${port}`,
    reuseExistingServer: !process.env.CI && process.env.P4U_ADMIN_E2E_PORT === undefined,
    timeout: 120_000,
  },
});
