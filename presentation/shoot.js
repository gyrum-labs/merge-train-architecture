// Shot every slide of the VISlide deck at its FINAL reveal step for visual QA.
// Hash routing is #<slide>/<step>; we pass each slide's real max step so every
// data-appear group is visible, then wait for entrance animations to settle.
const { chromium } = require('playwright');
const path = require('path');
const fs = require('fs');

const EXE = '/home/jon/.cache/ms-playwright/chromium-1223/chrome-linux64/chrome';
const URL = 'file:///tmp/opencode/pres/index.html';
const OUT = '/tmp/opencode/pres/shots';
const STEPS = { 1: 3, 2: 4, 3: 4, 4: 3, 5: 3, 6: 3, 7: 4, 8: 4, 9: 4, 10: 4, 11: 3, 12: 3 };

(async () => {
  fs.mkdirSync(OUT, { recursive: true });
  const browser = await chromium.launch({ executablePath: EXE });
  const page = await browser.newPage({ viewport: { width: 1920, height: 1080 } });
  const errors = [];
  page.on('pageerror', e => errors.push(String(e)));
  page.on('console', m => { if (m.type() === 'error') errors.push(m.text()); });
  for (let n = 1; n <= 12; n++) {
    await page.goto(URL + '#' + n + '/' + (STEPS[n] || 0));
    await page.waitForTimeout(3200);
    await page.screenshot({ path: path.join(OUT, 's' + String(n).padStart(2, '0') + '.png') });
  }
  console.log('slides shot: 12 | console/page errors:', errors.length ? errors.join(' ; ') : 'none');
  await browser.close();
})().catch(e => { console.error('ERR:', e.message.split('\n')[0]); process.exit(1); });
