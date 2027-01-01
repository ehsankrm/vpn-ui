const assert = require('node:assert/strict');
const { chromium } = require('playwright');

(async () => {
    const browser = await chromium.launch({ executablePath: process.env.NODE_UI_CHROME || '/usr/bin/chromium', headless: true, args: ['--no-sandbox'] });
    try {
        const base = process.env.PANEL_ACTIVITY_BASE;
        const page = await browser.newPage({ viewport: { width: 390, height: 844 } });
        page.setDefaultTimeout(10000);
        await page.routeWebSocket('**/ws', () => {});
        const errors = [];
        page.on('pageerror', error => errors.push(error.message));
        page.on('console', entry => { if (entry.type() === 'error') errors.push(entry.text()); });
        let expiryUnread = true;
        let changesReadThrough = 0;
        let paymentReadThrough = 0;
        let expiryScoped = false;
        let appChanges;
        let retention;
        let paymentReminders = false;
        let renewalNotices = true;
        let pendingPayment;
        let lowQuotaUnread = false;
        let lowValidityUnread = false;
        let lowValidityEnabled = true;
        const purges = {};
        let gatewayTarget = 'emergency';
        const recentlyUsedBalancers = new Set(['tunnel']);
        let loginVisibility;
        let renewalPlan;
        let clientPlan;
        let clientEnabled = false;
        let clientRenewalActive = true;
        let clientRenewalCount = 0;
        let clientLastRenewedAt = 0;
        let clientStatusRequest;
        const at = Date.now();
        const day = 86400000;
        const gb = 2 ** 30;
        let deletedClients = ['recover-client', 'purge-client', 'empty-client'].map((name, index) => ({
            id: index + 30, name, deletedAt: at,
        }));
        const deletedManager = { id: 40, name: 'recover-representative', deletedAt: at, clientCount: 4 };
        const login = { id: 2, kind: 'login', at, username: 'panel-owner', os: 'Windows', ip: '203.0.113.19' };
        const renewal = { id: 3, kind: 'autoRenewed', at, email: 'test-renewed', owner: 'test-representative', actor: 'renewal-operator' };
        const changeRows = [{
            id: 17, at, kind: 'deleted', email: 'removed-client', owner: 'panel-owner', actor: 'test-client-editor',
            details: { deleted: { quota: 12 * 2 ** 30, initialQuota: 10 * 2 ** 30, upload: 2 * 2 ** 30,
                download: 3 * 2 ** 30, lifetime: 8 * 2 ** 30, expiry: at + 864000000, period: 864000000, enabled: true } },
        }, {
            ...renewal, kind: 'renewed', changes: 'quota,expiry,inbounds,comment', actor: 'test-client-editor', comment: 'New client note',
            details: { quota: { before: 2 ** 30, after: 2 * 2 ** 30 },
                expiry: { before: at, after: at + 864000000 }, renewalPeriod: { before: 86400000, after: 864000000 },
                inbounds: [
                    { id: 1, name: 'Original inbound', protocol: 'vless', port: 443, before: true, after: null },
                    { id: 2, name: 'Replacement inbound', protocol: 'trojan', port: 8443, before: null, after: true },
                ],
                comment: { before: 'Old client note', after: 'New client note' }, usageReset: true },
        }];
        pendingPayment = { id: 15, kind: 'created', at, email: 'payment-client', enable: true,
            comment: 'Payment client note', owner: 'payment-owner', actor: 'payment-operator' };
        await page.route('**/test/panel/api/**', async route => {
            const url = new URL(route.request().url());
            const method = route.request().method();
            const path = url.pathname.split('/api/')[1];
            let obj = [];
            if (path === 'activity/notices') {
                const unreadChanges = changeRows.filter(row => row.id > changesReadThrough);
                const paymentUnread = paymentReminders && pendingPayment && pendingPayment.id > paymentReadThrough;
                obj = {
                    expired: expiryUnread ? { count: 1, through: 7, names: ['test-expired'] } : {},
                    changes: { count: unreadChanges.length, through: unreadChanges[0]?.id, names: unreadChanges.map(row => row.email) },
                    renewals: {},
                    payments: paymentUnread ? { count: 1, through: pendingPayment.id, names: [pendingPayment.email] } : {},
                    lowQuota: lowQuotaUnread ? { count: 1, through: 1, names: ['low-client'] } : {},
                    lowValidity: lowValidityUnread && lowValidityEnabled ? { count: 1, through: 1, names: ['expiring-client'] } : {},
                };
            } else if (path === 'activity/lowQuota') {
                obj = { enabled: true, rows: [{ id: 1, email: 'low-client', remaining: 8388608 }] };
            } else if (path === 'activity/lowValidity') {
                obj = { enabled: lowValidityEnabled, rows: [{ id: 2, email: 'expiring-client', expiryTime: at + day - 60000 }] };
            } else if (path === 'activity/lowValidity/settings') {
                lowValidityEnabled = route.request().postDataJSON().enabled;
            } else if (path === 'clients/edit/low-client' || path === 'clients/edit/expiring-client') {
                obj = { id: 1, email: path.split('/').at(-1), enable: true, totalGB: 2 ** 30, expiryTime: at + 864000000,
                    autoRenew: false, autoRenewLimit: 0, memberships: [], groupIds: [], credentials: {} };
            } else if (path === 'inbounds/autoRenewClient/low-client') {
                renewalPlan = route.request().postDataJSON();
            } else if (path === 'inbounds/autoRenewClient/test-expired') {
                clientPlan = route.request().postDataJSON();
                if (!clientRenewalActive && clientPlan.enabled === 'true') clientRenewalCount = 0;
                clientRenewalActive = clientPlan.enabled === 'true';
            } else if (path === 'inbounds/setAccountStatus') {
                clientStatusRequest = route.request().postDataJSON();
                if (clientStatusRequest.email === 'payment-client') pendingPayment.enable = clientStatusRequest.op === 'enable';
                else clientEnabled = clientStatusRequest.op === 'enable';
            } else if (path === 'activity/balancers') {
                obj = { selectionsAvailable: true, balancers: [
                    { tag: 'tunnel', strategy: 'gateway', members: ['master', 'backup', 'direct', 'blocked'],
                        emergency: ['emergency'], preferred: gatewayTarget, available: true,
                        last: { outbound: 'emergency', at }, recentlyUsed: recentlyUsedBalancers.has('tunnel') },
                    { tag: 'backup-balancer', strategy: 'failover', members: ['main-upstream', 'spare-upstream'],
                        preferred: 'main-upstream', available: true, last: { outbound: 'main-upstream', at },
                        recentlyUsed: recentlyUsedBalancers.has('backup-balancer') },
                    { tag: 'rotation', strategy: 'roundrobin', members: ['europe', 'asia'], fallback: 'spare',
                        available: true, last: { outbound: 'asia', at } },
                    { tag: 'latency', strategy: 'leastping', members: ['fast', 'slow'], preferred: 'fast', available: true },
                    { tag: 'load', strategy: 'leastload', members: ['one', 'two', 'three'], eligible: ['one', 'two'], available: true },
                ] };
            } else if (path === 'activity/payments') {
                obj = { enabled: paymentReminders, rows: paymentReminders && pendingPayment ? [pendingPayment] : [], more: false };
            } else if (path === 'activity/payments/settings') {
                paymentReminders = route.request().postDataJSON().enabled;
            } else if (path === 'activity/payments/confirm') {
                assert.ok(paymentReminders);
                assert.equal(route.request().postDataJSON().id, pendingPayment.id);
                pendingPayment = null;
            } else if (path === 'activity/logins') {
                obj = url.searchParams.get('before') === '2'
                    ? { rows: [{ ...login, id: 1, kind: 'logout', os: 'Android' }], more: false }
                    : { rows: [login], more: true };
                obj.accounts = [{ id: 4, username: 'delegate-one', enabled: true },
                    { id: 5, username: 'delegate-two', enabled: loginVisibility?.enabled ?? true }];
                obj.historyActors = [{ id: 7, username: 'login-actor' }];
            } else if (path === 'activity/logins/settings') {
                loginVisibility = route.request().postDataJSON();
            } else if (path === 'activity/renewals') {
                obj = { rows: [renewal], more: false, enabled: renewalNotices, historyActors: [{ id: 8, username: 'renewal-operator' }] };
            } else if (path === 'activity/logins/purge' || path === 'activity/renewals/purge') {
                purges[path] = route.request().postDataJSON();
            } else if (path === 'activity/renewals/settings') {
                renewalNotices = route.request().postDataJSON().enabled;
            } else if (path === 'activity/trash/client') {
                obj = { rows: deletedClients, more: false };
            } else if (path === 'activity/trash/manager') {
                obj = { rows: [deletedManager], more: false };
            } else if (path === 'activity/trash/client/restore' || path === 'activity/trash/client/delete') {
                const payload = route.request().postDataJSON();
                if (path.endsWith('/restore')) {
                    assert.deepEqual(payload, { id: 30, quotaBytes: 2.5 * 1024 ** 3, validityDays: 30 });
                } else {
                    assert.deepEqual(payload, { id: 31 });
                }
                const { id } = payload;
                deletedClients = deletedClients.filter(row => row.id !== id);
            } else if (path === 'activity/trash/client/empty') {
                assert.equal(route.request().postDataJSON().confirm, true);
                deletedClients = [];
            } else if (path === 'activity/changes/settings') {
                obj = { enabled: true, months: ['2026-11'] };
            } else if (path === 'activity/changes/retention') {
                retention = route.request().postDataJSON().days;
            } else if (path === 'clients/history/test-expired') {
                obj = { next: 0, events: [{ id: 1, kind: 'created', at, actor: 'test-client-editor',
                    details: { created: { quota: 5 * 2 ** 30, expiry: at + 864000000, period: 864000000 } }
                }] };
            } else if (path === 'activity/changes') {
                obj = { rows: changeRows, owners: ['test-client-editor'] };
            } else if (path === 'activity/apps' && method === 'POST') {
                assert.match(route.request().headers()['content-type'], /^application\/json/);
                appChanges = route.request().postDataJSON().apps;
            } else if (path === 'activity/notices/dismiss') {
                const payload = route.request().postDataJSON();
                if (payload.kind === 'expired' && payload.through === 7) expiryUnread = false;
                if (payload.kind === 'changes') changesReadThrough = Math.max(changesReadThrough, payload.through);
                if (payload.kind === 'payments') paymentReadThrough = Math.max(paymentReadThrough, payload.through);
                if (payload.kind === 'lowQuota') lowQuotaUnread = false;
                if (payload.kind === 'lowValidity') lowValidityUnread = false;
            } else if (path === 'inbounds/onlines') {
                obj = ['test-expired'];
            } else if (path === 'clients/list') {
                expiryScoped = url.searchParams.get('scope') === 'expired-own';
                obj = { rows: [{
                    id: 1, email: 'test-expired', groupIds: [], enable: clientEnabled,
                    expiryTime: clientLastRenewedAt ? clientLastRenewedAt + 30 * day : at + 14 * day,
                    renewalDuration: 30 * day, lastRenewedAt: clientLastRenewedAt,
                    autoRenew: clientRenewalActive, autoRenewCount: clientRenewalCount,
                    autoRenewLimit: clientPlan ? Number(clientPlan.limit) : 2,
                    up: clientLastRenewedAt ? 0 : 4 * gb, down: clientLastRenewedAt ? 0 : 6 * gb,
                    totalGB: (clientLastRenewedAt ? 20 : 10) * gb,
                    liveRate: { at, down: 137027403, up: 923 }, memberships: [{ inboundId: 1, port: 443, protocol: 'vless', remark: 'Test inbound' }],
                }], total: 1 };
            }
            await route.fulfill({ json: { success: true, obj } });
        });
        await page.goto(base + 'panel/activity/logins');
        const badge = page.getByRole('link', { name: 'Expired clients 1' });
        assert.equal(await badge.getAttribute('title'), 'test-expired');
        const changesBadge = page.getByRole('link', { name: 'Client change history 2' });
        assert.equal(await changesBadge.getAttribute('title'), 'removed-client\ntest-renewed');
        await page.getByRole('cell', { name: '203.0.113.19' }).waitFor();
        await page.getByRole('cell', { name: 'Windows' }).waitFor();
        await page.getByText('delegate-one', { exact: true }).click();
        await page.getByText('delegate-two', { exact: true }).click();
        const visibility = page.waitForResponse(response => response.url().endsWith('/activity/logins/settings'));
        await page.getByText('Allow this account to view its sign-in and sign-out history').locator('..').getByRole('switch').click();
        await visibility;
        assert.deepEqual(loginVisibility, { userId: 5, enabled: false });
        await page.getByRole('button', { name: 'Next' }).click();
        await page.getByRole('cell', { name: 'Android' }).waitFor();
        async function purgeFilteredHistory(kind, userId, date) {
            await page.getByLabel('Filter by account').selectOption(String(userId));
            const dateFilter = page.getByLabel('Delete through (UTC)');
            await dateFilter.fill(date);
            const response = page.waitForResponse(item => item.url().endsWith(`/activity/${kind}/purge`));
            await page.getByRole('button', { name: 'Delete', exact: true }).click();
            const confirmation = page.locator('.ant-popover:visible').filter({ hasText: 'Delete the matching activity records?' });
            await confirmation.getByRole('button', { name: 'Delete', exact: true }).click();
            await response;
            assert.deepEqual(purges[`activity/${kind}/purge`], { date, userId, scope: 'all' });
        }
        await purgeFilteredHistory('logins', 7, '2026-11-25');
        await badge.click();
        await page.waitForURL('**/panel/activity/expired');
        await page.getByRole('heading', { name: 'Expired clients' }).waitFor();
        await badge.waitFor({ state: 'hidden' });
        assert.ok(expiryScoped, 'the expired page must load only the logged-in owner’s expired clients');
        assert.equal(expiryUnread, false, 'viewing the expiry list marks the badge as read');
        await page.goto(base + 'panel/clients');
        await page.getByRole('heading', { name: 'Clients' }).waitFor();
        await page.locator('.bo-info-button').last().waitFor();
        await page.locator('.bo-lg-rates').waitFor();
        const renewStatus = page.locator('.bo-renew-status');
        try {
            await page.locator('.bo-renew-status--enabled').waitFor();
        } catch (error) {
            throw new Error(`Renewal indicator failed to render: ${errors.join('\n')}`, { cause: error });
        }
        const headers = await renewStatus.evaluate(node => {
            const cell = node.closest('td');
            return Array.from(cell.closest('table').tHead.rows[0].cells)
                .slice(cell.cellIndex - 1, cell.cellIndex + 2)
                .map(header => header.textContent.trim());
        });
        assert.deepEqual(headers, ['Email', 'Automatic renewal', 'Owner / reseller']);
        assert.equal(await renewStatus.locator('svg g').count(), 3);
        assert.ok(await renewStatus.evaluate(node => node.offsetHeight <= 34), 'renewal fits on one line');
        assert.match(await renewStatus.getAttribute('aria-label'), /^Enabled/);
        assert.equal(await renewStatus.locator('bdi').innerText(), '2');
        const enabledColor = await renewStatus.evaluate(node => getComputedStyle(node).color);
        const originalDeadline = await page.locator('.bo-lg-abs').innerText();
        clientRenewalCount = 1;
        clientLastRenewedAt = at;
        await page.evaluate(() => app.loadClients(true));
        assert.equal(await renewStatus.locator('bdi').innerText(), '1');
        assert.equal(await renewStatus.evaluate(node => getComputedStyle(node).color), enabledColor);
        assert.match(await page.locator('.bo-lg-figs').innerText(), /^0\b.*\/\s*20(?:\.0+)? GB/);
        assert.notEqual(await page.locator('.bo-lg-abs').innerText(), originalDeadline);
        assert.equal(await page.evaluate(() => app.clients[0].expiryTime), at + 30 * day);
        clientRenewalCount = 2;
        clientRenewalActive = false;
        await page.evaluate(() => app.loadClients(true));
        await page.locator('.bo-renew-status--enabled').waitFor({ state: 'detached' });
        assert.equal(await renewStatus.locator('bdi').innerText(), '0');
        assert.notEqual(await renewStatus.evaluate(node => getComputedStyle(node).color), enabledColor);
        for (const width of [390, 1440]) {
            await page.setViewportSize({ width, height: 844 });
            for (const zoom of [0.9, 1, 1.25, 1.5]) {
                await page.evaluate(zoom => { document.documentElement.style.zoom = zoom; }, zoom);
                const presence = await page.locator('.bo-lg-presence').evaluate(el => {
                    const status = el.querySelector('.bo-lg-seen').getBoundingClientRect();
                    const rate = el.querySelector('.bo-lg-rates').getBoundingClientRect();
                    const cell = el.closest('td').getBoundingClientRect();
                    const protocol = el.closest('tr').querySelector('.bo-lg-serving').closest('td').getBoundingClientRect();
                    const labels = [status, ...Array.from(el.querySelectorAll('bdi'), item => item.getBoundingClientRect())];
                    return { stacked: status.bottom <= rate.top + 1, contained: rate.bottom <= cell.bottom + 1 &&
                        labels.every(item => item.left >= cell.left - 1 && item.right <= cell.right + 1),
                        separated: labels.every(item => item.right <= protocol.left + 1 || item.left >= protocol.right - 1) };
                });
                assert.ok(presence.stacked && presence.contained && presence.separated,
                    `presence has its own cell at width ${width}, zoom ${zoom}: ${JSON.stringify(presence)}`);
                assert.ok(await renewStatus.evaluate(el => {
                    const box = el.getBoundingClientRect();
                    const cell = el.closest('td').getBoundingClientRect();
                    return box.left >= cell.left - 1 && box.right <= cell.right + 1;
                }), 'renewal badge stays within its column');
            }
        }
        await page.setViewportSize({ width: 390, height: 844 });
        for (const zoom of [1, 1.25]) {
            const positions = await page.evaluate(zoom => {
                document.documentElement.style.zoom = zoom;
                return [...document.querySelectorAll('.bo-info-button')].map(button => {
                    const outer = button.getBoundingClientRect();
                    const icon = button.querySelector('svg').getBoundingClientRect();
                    return { dx: icon.x + icon.width / 2 - outer.x - outer.width / 2,
                        dy: icon.y + icon.height / 2 - outer.y - outer.height / 2,
                        iconOnly: button.classList.contains('ant-btn-icon-only') };
                });
            }, zoom);
            assert.equal(positions.length, 2, 'both Account and Protocol Info buttons are present');
            for (const { dx, dy, iconOnly } of positions) {
                assert.ok(Math.abs(dy) <= 1.5, `info icon vertical alignment at zoom ${zoom}: ${dy}`);
                if (iconOnly) assert.ok(Math.abs(dx) <= 1.5, `info icon horizontal alignment at zoom ${zoom}: ${dx}`);
            }
        }
        await page.evaluate(() => { document.documentElement.style.zoom = 1; });
        await page.setViewportSize({ width: 1440, height: 900 });
        const accountSwitch = page.locator('.bo-lg-acts').getByRole('switch');
        for (const [op, checked] of [['enable', true], ['disable', false]]) {
            const response = page.waitForResponse(item => item.url().endsWith('/inbounds/setAccountStatus'));
            await accountSwitch.click();
            await response;
            assert.deepEqual(clientStatusRequest, { email: 'test-expired', op });
            await page.waitForFunction(value => {
                const control = document.querySelector('.bo-lg-acts .ant-switch');
                return control && control.classList.contains('ant-switch-checked') === value && !app.statusPending[1];
            }, checked);
        }
        await renewStatus.locator('.bo-renew-ring').click();
        const autoRenew = page.getByRole('dialog', { name: 'Automatic renewal' });
        await autoRenew.waitFor();
        assert.equal(await autoRenew.getByRole('tab').count(), 0, 'only renewal settings are present');
        await autoRenew.getByRole('switch', { name: 'Automatic renewal' }).click();
        await autoRenew.getByLabel('Total Flow (GB)').fill('2.5');
        await autoRenew.getByLabel('Package duration (days)').fill('30');
        await autoRenew.getByLabel('Automatic renewal limit').fill('2');
        const saveClientPlan = page.waitForResponse(item => item.url().endsWith('/inbounds/autoRenewClient/test-expired'));
        await autoRenew.getByRole('button', { name: 'Save' }).click();
        await saveClientPlan;
        await autoRenew.waitFor({ state: 'hidden' });
        assert.deepEqual(clientPlan, { enabled: 'true', limit: '2', setPlan: 'true', resetCount: 'false', quota: String(2.5 * 2 ** 30), duration: String(30 * 86400000) });
        await renewStatus.click();
        await autoRenew.getByRole('switch', { name: 'Automatic renewal' }).click();
        await autoRenew.getByRole('button', { name: 'Save' }).click();
        await autoRenew.waitFor({ state: 'hidden' });
        await page.locator('.bo-renew-status--enabled').waitFor({ state: 'detached' });
        assert.match(await renewStatus.getAttribute('aria-label'), /^Disabled/);
        assert.equal(clientPlan.enabled, 'false');
        const emailHeader = page.getByRole('columnheader', { name: 'Email' });
        const renewHeader = page.getByRole('columnheader', { name: 'Automatic renewal' });
        for (const sort of ['auto-renew-desc', 'auto-renew-asc']) {
            const sorted = page.waitForRequest(request => new URL(request.url()).searchParams.get('sort') === sort);
            await renewHeader.locator('.ant-table-column-sorters').click();
            await sorted;
        }
        await page.evaluate(() => app.pickSort('newest'));
        const emailSorter = emailHeader.locator('.ant-table-column-sorters');
        const headerColors = () => emailHeader.evaluate(async header => {
            await Promise.all(header.getAnimations().map(animation => animation.finished));
            return {
                background: getComputedStyle(header).backgroundColor,
                text: getComputedStyle(header.querySelector('.ant-table-column-title')).color,
            };
        });
        for (const ultraDark of [false, true]) {
            await page.evaluate(ultraDark => {
                if (themeSwitcher.isUltra !== ultraDark) themeSwitcher.toggleUltra();
            }, ultraDark);
            for (const sorted of [false, true]) {
                if (sorted) await emailSorter.click();
                await page.mouse.move(0, 0);
                assert.equal(await emailHeader.evaluate(header => header.classList.contains('ant-table-column-sort')), sorted);
                const resting = await headerColors();
                await emailSorter.hover();
                assert.deepEqual(await headerColors(), resting,
                    `client header keeps its colors on hover (ultra-dark: ${ultraDark}, sorted: ${sorted})`);
            }
            await page.evaluate(() => app.pickSort('newest'));
        }
        await page.evaluate(() => themeSwitcher.toggleUltra());
        await page.getByRole('button', { name: 'Account Info', exact: true }).click();
        await page.getByRole('button', { name: /Logs/ }).click();
        const history = page.locator('.account-client-history');
        await history.locator('summary').waitFor();
        await history.getByText('test-client-editor', { exact: true }).waitFor();
        assert.match(await history.locator('summary').innerText(), /5(?:[.,]00)?\s*GB.*10 days/);
        await history.locator('summary').click();
        assert.match(await history.locator('.panel-activity-details').innerText(), /Initial validity.*10 days/);
        await page.locator('.ant-modal').filter({ has: history }).locator('.ant-modal-close').click();
        await history.waitFor({ state: 'hidden' });
        await page.locator('.ant-modal:visible').filter({ has: page.getByRole('button', { name: /Logs/ }) })
            .locator('.ant-modal-close').click();
        await page.getByRole('button', { name: 'Activity', exact: true }).click();
        const renewalLink = page.getByRole('link', { name: 'Automatic renewals' });
        await renewalLink.waitFor();
        await page.mouse.move(0, 0);
        const menuColor = await renewalLink.evaluate(link => {
            const reference = document.createElement('span');
            reference.style.color = 'var(--text-2)';
            document.body.append(reference);
            const result = { actual: getComputedStyle(link).color, gray: getComputedStyle(reference).color };
            reference.remove();
            return result;
        });
        assert.equal(menuColor.actual, menuColor.gray, 'Activity uses the same gray as other panel labels');
        await renewalLink.click();
        await page.getByRole('cell', { name: 'test-renewed' }).waitFor();
        await page.getByRole('columnheader', { name: 'Client owner' }).waitFor();
        await page.getByRole('cell', { name: 'test-representative' }).waitFor();
        await page.getByRole('columnheader', { name: 'Changed by' }).waitFor();
        await page.getByRole('cell', { name: 'renewal-operator' }).waitFor();
        const renewalPreference = page.getByRole('switch', { name: 'Show automatic renewal notifications', checked: true });
        await renewalPreference.click();
        await page.getByRole('switch', { name: 'Show automatic renewal notifications', checked: false }).waitFor();
        assert.equal(renewalNotices, false);
        await page.getByRole('cell', { name: 'test-renewed' }).waitFor();
        await purgeFilteredHistory('renewals', 8, '2026-11-25');
        const firstHistoryRead = page.waitForResponse(response => response.url().endsWith('/activity/notices/dismiss'));
        await changesBadge.click();
        await page.getByRole('columnheader', { name: 'Client owner' }).waitFor();
        await firstHistoryRead;
        await changesBadge.waitFor({ state: 'hidden' });
        assert.equal(changesReadThrough, 17, 'opening the latest client history acknowledges those changes');
        const editRow = page.getByRole('row').filter({ hasText: 'test-renewed' });
        await editRow.getByRole('cell', { name: 'test-representative' }).waitFor();
        await editRow.getByRole('cell', { name: 'test-client-editor' }).waitFor();
        const detailBox = editRow.locator('.panel-activity-detail-box');
        assert.equal(await detailBox.getAttribute('open'), null, 'details start collapsed');
        await detailBox.locator('summary').click();
        const details = await editRow.locator('.panel-activity-details').innerText();
        assert.match(details, /1(?:[.,]00)?\s*GB.*2(?:[.,]00)?\s*GB/);
        assert.match(details, /Renewal period.*10 days/);
        assert.match(details, /Current usage reset to zero/);
        assert.match(details, /− Original inbound .*443/);
        assert.match(details, /[+] Replacement inbound .*8443/);
        assert.match(details, /Old client note → New client note/);
        assert.equal(await editRow.locator('.panel-activity-client-comment').textContent(), 'New client note');
        const deletedRow = page.getByRole('row').filter({ hasText: 'removed-client' });
        await deletedRow.getByRole('cell', { name: 'panel-owner' }).waitFor();
        await deletedRow.locator('summary').click();
        const deletedDetails = await deletedRow.locator('.panel-activity-details').innerText();
        assert.match(deletedDetails, /Initial quota.*10(?:[.,]00)?\s*GB/);
        assert.match(deletedDetails, /Remaining quota.*7(?:[.,]00)?\s*GB/);
        assert.match(deletedDetails, /Usage.*5(?:[.,]00)?\s*GB/);
        changeRows.unshift({ id: 18, kind: 'created', at, email: 'new-client', owner: 'panel-owner', actor: 'test-client-editor' });
        await page.evaluate(() => window.dispatchEvent(new Event('panel-activity-refresh')));
        const newChanges = page.getByRole('link', { name: 'Client change history 1' });
        await newChanges.waitFor();
        assert.equal(await newChanges.getAttribute('title'), 'new-client');
        const nextHistoryRead = page.waitForResponse(response => response.url().endsWith('/activity/notices/dismiss'));
        await page.reload();
        await page.getByRole('cell', { name: 'new-client' }).waitFor();
        await nextHistoryRead;
        await newChanges.waitFor({ state: 'hidden' });
        assert.equal(changesReadThrough, 18);
        await page.getByRole('switch').last().click();
        await page.getByRole('spinbutton', { name: 'Keep logs for this many days' }).fill('60');
        const retentionSaved = page.waitForResponse(response => response.url().endsWith('/activity/changes/retention'));
        await page.getByRole('button', { name: 'Save' }).click();
        await retentionSaved;
        assert.equal(retention, 60);
        await page.getByRole('button', { name: 'Activity', exact: true }).click();
        await page.getByRole('link', { name: 'Subscription app downloads' }).click();
        await page.getByRole('button', { name: 'Create' }).click();
        await page.getByRole('textbox', { name: 'App name' }).fill('Test App');
        await page.getByRole('textbox', { name: 'Download URL' }).fill('https://example.com/download');
        const saved = page.waitForResponse(response => response.url().endsWith('/activity/apps') && response.request().method() === 'POST');
        await page.getByRole('button', { name: 'Save' }).click();
        await saved;
        assert.deepEqual(appChanges, [{ platform: 'android', name: 'Test App', url: 'https://example.com/download' }]);
        await page.getByRole('button', { name: 'Activity', exact: true }).click();
        await page.getByRole('link', { name: 'Pending payments', exact: true }).click();
        const payments = page.getByRole('link', { name: 'Pending payments 1' });
        const preference = page.getByRole('switch', { name: 'Remind me about client payments' });
        const customer = page.getByRole('cell', { name: /^payment-client\b/ });
        await preference.waitFor();
        await payments.waitFor({ state: 'hidden' });
        await preference.click();
        await customer.waitFor();
        await page.getByRole('columnheader', { name: 'Client owner' }).waitFor();
        await page.getByRole('cell', { name: 'payment-owner' }).waitFor();
        assert.equal(await customer.locator('.panel-activity-client-comment').innerText(), 'Payment client note');
        const paymentRow = page.getByRole('row').filter({ hasText: 'payment-client' });
        const paymentSwitch = paymentRow.getByRole('switch');
        for (const width of [390, 1440]) {
            await page.setViewportSize({ width, height: 900 });
            for (const direction of ['ltr', 'rtl']) {
                assert.ok(await paymentSwitch.evaluate((control, dir) => {
                    const table = control.closest('table');
                    table.dir = dir;
                    const bounds = control.getBoundingClientRect();
                    const cell = control.closest('td').getBoundingClientRect();
                    const header = table.querySelector('th.panel-payment-status').getBoundingClientRect();
                    const center = rect => (rect.left + rect.right) / 2;
                    return Math.abs(center(bounds) - center(cell)) <= 1 && Math.abs(center(bounds) - center(header)) <= 1;
                }, direction), `payment switch is centered at ${width}px in ${direction}`);
            }
        }
        await paymentSwitch.evaluate(control => control.closest('table').removeAttribute('dir'));
        for (const [label, op] of [['Enabled', 'disable'], ['Disabled', 'enable']]) {
            const changed = page.waitForResponse(response => response.url().endsWith('/inbounds/setAccountStatus'));
            await paymentRow.getByRole('switch', { name: `${label} · payment-client` }).click();
            await changed;
            assert.deepEqual(clientStatusRequest, { email: 'payment-client', op });
            assert.equal(pendingPayment.id, 15);
            await paymentRow.getByRole('switch', { name: `${op === 'enable' ? 'Enabled' : 'Disabled'} · payment-client` }).waitFor();
        }
        await payments.waitFor();
        assert.equal(await payments.getAttribute('title'), 'payment-client');
        await page.locator('.panel-activity-badge').filter({ has: payments }).getByRole('button', { name: 'Close' }).click();
        await payments.waitFor({ state: 'hidden' });
        await customer.waitFor();
        assert.equal(paymentReadThrough, 15);
        await page.getByRole('link', { name: 'Close', exact: true }).click();
        await page.waitForURL('**/panel/clients');
        assert.equal(pendingPayment.id, 15, 'dismissing the badge never approves a payment');
        await page.goto(base + 'panel/activity/logins');
        await page.getByRole('cell', { name: 'panel-owner' }).waitFor();
        await payments.waitFor({ state: 'hidden' });
        pendingPayment = { ...pendingPayment, id: 16, kind: 'renewed' };
        await page.evaluate(() => window.dispatchEvent(new Event('panel-activity-refresh')));
        await payments.click();
        await customer.waitFor();
        const confirm = page.getByRole('button', { name: 'Confirm payment', exact: true });
        await confirm.click();
        const prompt = page.locator('.ant-popover:visible').filter({ hasText: 'Has the client paid for the latest change?' });
        await prompt.getByRole('button', { name: 'Cancel' }).click();
        await prompt.waitFor({ state: 'hidden' });
        assert.equal(pendingPayment.id, 16);
        await confirm.click();
        await prompt.getByRole('button', { name: 'Confirm payment', exact: true }).click();
        await page.getByText('No payments awaiting confirmation').waitFor();
        await payments.waitFor({ state: 'hidden' });
        assert.equal(pendingPayment, null);
        const preferenceSaved = page.waitForResponse(response => response.url().endsWith('/activity/payments/settings'));
        await preference.click();
        await preferenceSaved;
        await page.getByRole('switch', { name: 'Remind me about client payments', checked: false }).waitFor();
        assert.equal(paymentReminders, false);
        await page.getByRole('button', { name: 'Activity', exact: true }).click();
        await page.getByRole('link', { name: 'Recycle bin' }).click();
        const myClients = page.getByRole('button', { name: 'My clients', pressed: true });
        await myClients.waitFor();
        for (const width of [390, 1280]) {
            await page.setViewportSize({ width, height: 844 });
            const scopes = await page.locator('.panel-trash-scopes button').evaluateAll(buttons =>
                buttons.map(button => ({
                    top: button.getBoundingClientRect().top,
                    color: getComputedStyle(button).backgroundColor,
                    weight: Number(getComputedStyle(button).fontWeight),
                }))
            );
            assert.equal(scopes[0].top, scopes[1].top, 'recycle bin scopes stay on one row');
            assert.notEqual(scopes[0].color, scopes[1].color, 'the selected scope has a distinct fill');
            assert.ok(scopes[0].weight > scopes[1].weight);
        }
        await page.locator('.panel-trash-table td').first().waitFor();
        const cells = await page.locator('.panel-trash-table td').evaluateAll(cells =>
            cells.map(cell => {
                const style = getComputedStyle(cell);
                return [style.paddingTop, style.paddingBottom, style.verticalAlign];
            })
        );
        assert.ok(cells.every(cell => cell[0] === '6px' && cell[0] === cell[1] && cell[2] === 'middle'));
        const recover = page.getByRole('row').filter({ hasText: 'recover-client' });
        await recover.getByRole('button', { name: 'Restore' }).click();
        const restore = page.getByRole('dialog');
        const confirmRestore = restore.getByRole('button', { name: 'Restore' });
        await restore.getByRole('button', { name: 'Cancel' }).click();
        assert.equal(deletedClients.length, 3);
        await restore.waitFor({ state: 'hidden' });
        await recover.getByRole('button', { name: 'Restore' }).click();
        assert.ok(await confirmRestore.isDisabled());
        await restore.getByRole('spinbutton', { name: 'Total Flow' }).fill('2.5');
        assert.ok(await confirmRestore.isDisabled());
        await restore.getByRole('spinbutton', { name: 'Expiry (days)' }).fill('30');
        await confirmRestore.click();
        await recover.waitFor({ state: 'hidden' });
        await restore.waitFor({ state: 'hidden' });
        const purge = page.getByRole('row').filter({ hasText: 'purge-client' });
        await purge.getByRole('button', { name: 'Delete permanently' }).click();
        const purgePrompt = page.locator('.ant-popover:visible').filter({ hasText: 'Permanently delete this entry?' });
        await purgePrompt.getByRole('button', { name: 'Cancel' }).click();
        assert.equal(deletedClients.length, 2);
        await purge.getByRole('button', { name: 'Delete permanently' }).click();
        await purgePrompt.getByRole('button', { name: 'Delete', exact: true }).click();
        await purge.waitFor({ state: 'hidden' });
        await page.getByRole('button', { name: 'Empty recycle bin' }).click();
        const emptyPrompt = page.locator('.ant-popover:visible').filter({ hasText: 'Permanently delete all entries in this section?' });
        await emptyPrompt.getByRole('button', { name: 'Cancel' }).click();
        await emptyPrompt.waitFor({ state: 'hidden' });
        assert.equal(deletedClients.length, 1);
        await page.getByRole('button', { name: 'Empty recycle bin' }).click();
        await emptyPrompt.getByRole('button', { name: 'Empty recycle bin' }).click();
        await page.getByRole('cell', { name: 'empty-client' }).waitFor({ state: 'hidden' });
        assert.equal(deletedClients.length, 0);
        await page.getByRole('button', { name: 'Administrators and representatives', pressed: false }).click();
        await page.getByRole('cell', { name: deletedManager.name }).waitFor();
        await page.getByRole('button', { name: 'Administrators and representatives', pressed: true }).waitFor();
        lowQuotaUnread = true;
        await page.evaluate(() => window.dispatchEvent(new Event('panel-activity-refresh')));
        const lowQuotaBadge = page.getByRole('link', { name: 'Clients below 1 GB 1' });
        const lowQuotaRead = page.waitForResponse(response => response.url().endsWith('/activity/notices/dismiss'));
        await lowQuotaBadge.click();
        await page.getByRole('cell', { name: 'low-client' }).waitFor();
        await lowQuotaRead;
        await lowQuotaBadge.waitFor({ state: 'hidden' });
        assert.equal(lowQuotaUnread, false);
        // A previous section can leave its inbound editor pane open on the narrow viewport.
        // Close that modal before opening the client editor; forcing the click would hit the overlay.
        const openInboundPane = page.locator('.bo-cf-pane:visible');
        if (await openInboundPane.count()) {
            await page.keyboard.press('Escape');
            await openInboundPane.first().waitFor({ state: 'hidden' });
        }
        await page.getByRole('row', { name: /low-client/ }).getByRole('button', { name: 'Edit' }).click();
        const editClient = page.getByRole('dialog');
        await editClient.getByRole('switch', { name: 'Automatic renewal' }).click();
        const renewalFields = await editClient.locator('.bo-cf-renew-plan input').evaluateAll(inputs =>
            inputs.map(input => input.getBoundingClientRect().top));
        assert.equal(renewalFields.length, 3);
        assert.ok(Math.max(...renewalFields) - Math.min(...renewalFields) <= 1, 'renewal input tops align when labels wrap');
        await editClient.getByLabel('Total Flow (GB)').fill('1.5');
        await editClient.getByLabel('Package duration (days)').fill('8');
        const renewed = page.waitForResponse(response => response.url().endsWith('/autoRenewClient/low-client'));
        await editClient.getByRole('button', { name: 'Save · Automatic renewal' }).click();
        await renewed;
        assert.deepEqual(renewalPlan, { enabled: 'true', limit: '0', resetCount: 'false', setPlan: 'true', quota: String(1.5 * 2 ** 30), duration: String(8 * 86400000) });
        // Saving can leave a responsive inbound pane above the client table; dismiss it before reopening the editor.
        if (await openInboundPane.count()) {
            await page.keyboard.press('Escape');
            await openInboundPane.first().waitFor({ state: 'hidden' });
        }
        await page.getByRole('row', { name: /low-client/ }).getByRole('button', { name: 'Edit' }).click();
        await editClient.waitFor({ state: 'visible' });
        await editClient.getByRole('switch', { name: 'Automatic renewal' }).click();
        await editClient.getByLabel('Total Flow (GB)').fill('');
        await editClient.getByLabel('Package duration (days)').fill('');
        const inherited = page.waitForResponse(response => response.url().endsWith('/autoRenewClient/low-client'));
        await editClient.getByRole('button', { name: 'Save · Automatic renewal' }).click();
        await inherited;
        assert.deepEqual(renewalPlan, { enabled: 'true', limit: '0', resetCount: 'false', setPlan: 'true' });
        await editClient.getByRole('button', { name: 'Close', exact: true }).last().click();
        await editClient.waitFor({ state: 'hidden' });
        lowValidityUnread = true;
        await page.evaluate(() => window.dispatchEvent(new Event('panel-activity-refresh')));
        const validityBadge = page.getByRole('link', { name: 'Clients expiring within 1 day 1' });
        assert.equal(await validityBadge.getAttribute('title'), 'expiring-client');
        await page.locator('.panel-activity-badge--low-validity').getByRole('button', { name: 'Close' }).click();
        await validityBadge.waitFor({ state: 'hidden' });
        assert.equal(lowValidityUnread, false);
        await page.getByRole('button', { name: 'Activity', exact: true }).click();
        await page.getByRole('link', { name: 'Clients expiring within 1 day', exact: true }).click();
        await page.getByRole('cell', { name: 'expiring-client' }).waitFor();
        await page.getByRole('switch', { name: 'Show upcoming expiry notices', checked: true }).click();
        await page.getByRole('switch', { name: 'Show upcoming expiry notices', checked: false }).waitFor();
        assert.equal(lowValidityEnabled, false);
        await page.getByRole('row', { name: /expiring-client/ }).getByRole('button', { name: 'Edit' }).click();
        await editClient.getByRole('switch', { name: 'Automatic renewal' }).waitFor();
        await editClient.getByRole('button', { name: 'Close', exact: true }).last().click();
        await editClient.waitFor({ state: 'hidden' });
        await page.getByRole('button', { name: 'Activity', exact: true }).click();
        assert.equal(await page.getByRole('link', { name: 'Gateway', exact: true }).count(), 0);
        await page.getByRole('link', { name: 'Balancer status', exact: true }).click();
        const tunnel = page.locator('.panel-balancer-card').filter({ hasText: 'tunnel' });
        const rotation = page.locator('.panel-balancer-card').filter({ hasText: 'rotation' });
        const latency = page.locator('.panel-balancer-card').filter({ hasText: 'latency' });
        await rotation.getByText('Last routed connection').waitFor();
        assert.equal(await rotation.locator('.panel-balancer-selection bdi').textContent(), 'asia');
        const failover = page.locator('.panel-balancer-card').filter({ hasText: 'backup-balancer' });
        await tunnel.getByText('Recently used', { exact: true }).waitFor();
        const highlighted = page.locator('.panel-balancer-card--active');
        assert.equal(await highlighted.count(), 1);
        assert.equal(await failover.locator('.panel-balancer-summary').getByText('main-upstream', { exact: true }).count(), 2);
        assert.equal(await rotation.getByText('Preferred route', { exact: true }).count(), 0);
        assert.match(await latency.locator('.panel-balancer-summary').innerText(), /fast/);
        const routes = tunnel.locator('details');
        assert.equal(await routes.evaluate(element => element.open), false);
        assert.match(await tunnel.locator('.panel-balancer-summary').innerText(), /emergency/i);
        await routes.locator('summary').click();
        const emergencyTitle = tunnel.getByRole('heading', { name: 'Emergency outbounds' });
        await emergencyTitle.waitFor();
        assert.ok(await emergencyTitle.evaluate(element => {
            const reference = document.createElement('span');
            reference.style.color = 'var(--text-2)';
            element.append(reference);
            return getComputedStyle(element).color === getComputedStyle(reference).color;
        }), 'the emergency heading matches the theme text');
        assert.deepEqual(await routes.locator('.panel-gateway-route bdi').allTextContents(), ['master', 'backup', 'emergency']);
        gatewayTarget = 'backup';
        recentlyUsedBalancers.delete('tunnel');
        recentlyUsedBalancers.add('backup-balancer');
        await page.getByRole('button', { name: 'Refresh' }).click();
        await failover.getByText('Recently used', { exact: true }).waitFor();
        assert.equal(await highlighted.count(), 1);
        assert.match(await tunnel.locator('.panel-balancer-summary').innerText(), /Preferred route\s+backup/);
        recentlyUsedBalancers.clear();
        await page.getByRole('button', { name: 'Refresh' }).click();
        await highlighted.waitFor({ state: 'detached' });
        assert.deepEqual(errors, []);
    } finally {
        await browser.close();
    }
})().catch(error => { console.error(error); process.exit(1); });
