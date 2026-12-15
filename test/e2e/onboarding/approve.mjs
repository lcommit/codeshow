// The "browser" for hosted-mode `codeshow setup` in test/e2e/onboarding: setup runs
// $CODESHOW_BROWSER <url>, which is this script (through a tiny shell wrapper). It plays the
// streamer: signs in with the fake GitHub, checks the approval page, clicks "Create the key",
// and waits for the loopback page. Screenshots go to $CS_FRAMES. Output: $CS_BROWSER_LOG.
//   node approve.mjs <authorize-url>
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { createRequire } from 'node:module';

const url = process.argv[2];
const WORK = process.env.CODESHOW_BUILD_DIR || path.join(os.homedir(), '.cache/codeshow-build');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(WORK, 'playwright/browsers');
const { chromium } = createRequire(path.join(WORK, 'playwright/'))('playwright');
const logFile = process.env.CS_BROWSER_LOG;
const log = (...a) => fs.appendFileSync(logFile, a.join(' ') + '\n');
const shot = (page, name) => page.screenshot({ path: path.join(process.env.CS_FRAMES, `onboarding-hosted-browser-${name}.png`) });

const browser = await chromium.launch();
try {
	const page = await (await browser.newContext({ viewport: { width: 1000, height: 700 } })).newPage();
	log('open', new URL(url).pathname);
	await page.goto(url);
	if (/\/signin/.test(page.url())) {
		log('signin page (not signed in yet)');
		await shot(page, '1-signin');
		await page.locator('#github').click();
		await page.locator('#login').fill('streamer');
		await page.locator('#authorize').click();
	}
	await page.waitForURL(/\/cli\/authorize/, { timeout: 15000 });
	await page.locator('#approve').waitFor();
	const text = await page.locator('body').innerText();
	log('approval page:', JSON.stringify(text.replace(/\s+/g, ' ').slice(0, 300)));
	await shot(page, '2-approve');
	await page.locator('#approve').click();
	await page.waitForLoadState('load');
	await page.waitForTimeout(800);
	const after = await page.locator('body').innerText();
	log('after approve:', page.url().replace(/[?#].*/, ''), JSON.stringify(after.replace(/\s+/g, ' ').slice(0, 300)));
	// The key must never be visible in the browser.
	if (/cs_live_[A-Za-z0-9]/.test(after + text)) { log('KEY-VISIBLE-IN-BROWSER'); }
	await shot(page, '3-done');
	log('ok');
} catch (e) {
	log('error', String(e));
} finally {
	await browser.close();
}
