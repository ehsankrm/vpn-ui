'use strict';

const assert = require('node:assert/strict');
const { chromium } = require('playwright');

(async () => {
    const browser = await chromium.launch({
        headless: true,
        executablePath: process.env.NODE_UI_CHROME || undefined,
        args: ['--no-sandbox', '--disable-dev-shm-usage'],
    });
    try {
        const base = process.env.TRUSTED_UI_BASE;
        const fa = process.env.TRUSTED_UI_LANG === 'fa-IR';
        const context = await browser.newContext({ locale: process.env.TRUSTED_UI_LANG });
        await context.addInitScript(dark => localStorage.setItem('dark-mode', dark), fa);
        await context.route('**/panel/api/activity/notices', route => route.fulfill({ json: { success: true, obj: {} } }));
        await context.route('**/panel/api/clients/groups', route => route.fulfill({ json: { success: true, obj: [] } }));
        const page = await context.newPage();
        await page.setViewportSize(fa ? { width: 390, height: 844 } : { width: 1280, height: 900 });
        const errors = [];
        page.on('pageerror', error => errors.push(error.message));
        page.setDefaultTimeout(7500);
        const login = await page.request.post(base + 'login', {
            form: { username: 'trusted-browser-owner', password: 'trusted-browser-password' },
        });
        assert.equal((await login.json()).success, true);

        await page.goto(base + 'panel/security');
        const section = page.locator('#trusted-devices');
        await section.waitFor();
        await section.getByRole('switch').click();
        await section.locator('form').first().getByRole('button', { name: fa ? 'ذخیره' : 'Save', exact: true }).click();
        const trust = section.getByRole('button', { name: fa ? 'اعتماد به این دستگاه' : 'Trust this device' });
        await trust.click();
        await page.keyboard.press('Escape');
        await trust.waitFor();
        await trust.click();
        const enrollment = page.locator('.ant-modal').filter({ hasText: fa ? 'اعتماد به این دستگاه' : 'Trust this device' });
        const fields = enrollment.locator('input[type=password]');
        await fields.nth(0).fill('123456');
        await fields.nth(1).fill('123456');
        await fields.nth(2).fill('trusted-browser-password');
        await enrollment.locator('button[type=submit]').click();
        await page.locator('#panel-lock-now').waitFor();
        const second = await context.newPage();
        await second.goto(base + 'panel/security');
        await second.locator('#panel-lock-now').waitFor();
        const card = page.locator('#trusted-devices .ant-card');
        assert.equal(await card.isVisible(), true);
        assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, 'device card must fit viewport');

        const draft = page.locator('input[autocomplete=new-password]');
        await draft.fill('unsaved-draft');
        await page.locator('#panel-lock-now').click();
        await page.locator('#panel-device-lock[open]').waitFor();
        await second.locator('#panel-device-lock[open]').waitFor();
        assert.equal(await page.locator('#panel-device-lock').evaluate(el => getComputedStyle(el).backgroundColor), fa ? 'rgb(21, 31, 49)' : 'rgb(255, 255, 255)');
        await second.reload();
        await second.locator('#panel-device-lock[open]').waitFor();
        await second.locator('#device-unlock-pin').fill('123456');
        await second.locator('#device-unlock-form button[type=submit]').click();
        await second.locator('#panel-lock-now').waitFor();
        await page.locator('#panel-device-lock[open]').waitFor({ state: 'hidden' });
        assert.equal(new URL(second.url()).pathname, new URL(base + 'panel/security').pathname);
        assert.equal(await draft.inputValue(), 'unsaved-draft');

        await page.goto(base + 'panel/clients');
        await page.waitForFunction(() => typeof clientMembershipModal !== 'undefined');
        await page.evaluate(async () => {
            await clientMembershipModal.show({});
            clientMembershipModal.tab = 'limits';
        });
        const fairUse = page.locator('.bo-cf-switch').filter({ hasText: fa ? 'مصرف منصفانه' : 'Fair use' });
        await fairUse.getByRole('switch').click();
        const modal = page.locator('.ant-modal').filter({ hasText: fa ? 'مصرف منصفانه' : 'Fair use' });
        assert.equal(await modal.locator('.ant-modal-footer .ant-btn-primary').isDisabled(), true);
        await page.evaluate(() => {
            Object.assign(clientMembershipModal.fairUse, {threshold: 5, down: 4.2, up: 2.1, showOnSub: true});
        });
        assert.equal(await modal.locator('.ant-modal-footer .ant-btn-primary').isDisabled(), false);
        assert.equal(await page.evaluate(() => clientMembershipModal.entryFor('vless', 'test@example.com').fairUse.showOnSub), true);
        assert.deepEqual(errors, []);
        console.log('Trusted devices and fair-use forms passed theme, viewport, lock, reload and input checks');
    } finally {
        await browser.close();
    }
})().catch(error => {
    console.error(error);
    process.exitCode = 1;
});
