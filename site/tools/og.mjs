#!/usr/bin/env node
// Renders site/tools/og.html into site/src/img/og.png (1200×630, the social card) and
// site/src/img/apple-touch-icon.png (180×180) with Playwright's Chromium.
//   node site/tools/og.mjs          (after site/tools/screens.mjs, which makes viewer-desktop.webp)
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { createRequire } from 'node:module';

const HERE = import.meta.dirname;
const PW = process.env.PLAYWRIGHT_DIR || path.join(os.homedir(), '.cache/codeshow-lite/playwright');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= path.join(PW, 'browsers');
const { chromium } = createRequire(path.join(PW, 'package.json'))('playwright');
const url = pathToFileURL(path.join(HERE, 'og.html')).href;
const b = await chromium.launch();
const page = await b.newPage({ viewport: { width: 1200, height: 630 } });
await page.goto(url);
await page.evaluate(() => document.fonts.ready);
await page.screenshot({ path: path.join(HERE, '../src/img/og.png') });
await page.setViewportSize({ width: 180, height: 180 });
await page.evaluate(() => document.body.classList.add('icon'));
await page.screenshot({ path: path.join(HERE, '../src/img/apple-touch-icon.png'), omitBackground: false });
await b.close();
console.log('site/src/img/og.png, site/src/img/apple-touch-icon.png');
