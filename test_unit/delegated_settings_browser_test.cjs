'use strict';
const assert = require('node:assert/strict');
const {chromium} = require('playwright');
(async () => {
 const browser = await chromium.launch({headless:true, executablePath:process.env.NODE_UI_CHROME || undefined, args:['--no-sandbox']});
 try {
  const page = await browser.newPage(); const errors=[]; const requests=[];
  page.on('pageerror',error=>errors.push(String(error)));
  page.on('request',request=>requests.push(request.url()));
  await page.goto(process.env.SETTINGS_UI_URL,{waitUntil:'networkidle'});
  await page.waitForFunction(()=>typeof app !== 'undefined' && app.loadingStates && app.loadingStates.fetched);
  const sections=page.locator('.bo-secnav-sec');
  const owner=process.env.SETTINGS_UI_OWNER==='owner';
  assert.equal(await sections.count(),owner?7:6,'central Telegram settings are reserved for the owner');
  assert.equal(requests.some(url=>url.includes('/ssl/status')),false);
  assert.equal(requests.some(url=>url.endsWith('/setting/service')),false);
  assert.equal(requests.some(url=>url.endsWith('/telegramOutboundTags')),false);
  await page.locator('[data-section="1"] .ant-collapse-header').nth(4).click();
  const zonePicker=page.locator('#panel-time-zone');
  await zonePicker.locator('.ant-select').click();
  await zonePicker.locator('input').fill('Tehran');
  await page.locator('.ant-select-dropdown:visible').getByText('Asia/Tehran',{exact:true}).click();
  assert.equal(await page.evaluate(()=>app.allSetting.timeLocation),'Asia/Tehran');
  if (owner) await Promise.all([page.waitForResponse(r=>r.url().endsWith('/telegramOutboundTags')),sections.nth(2).click()]);
  await Promise.all([page.waitForResponse(r=>r.url().endsWith('/setting/service/log')),sections.nth(owner?5:4).click()]);
  await sections.nth(owner?6:5).click();
  await page.waitForFunction(()=>app.ssl && app.ssl.status !== null);
  assert.equal(await page.evaluate(()=>app.settingKeys.includes('tgBotToken')),true);
  assert.equal(await page.evaluate(()=>app.allSetting.tgBotToken),owner?'browser-private-token':'');
  await page.evaluate(owner=>{app.allSetting.pageSize=35;app.allSetting.subTitle='Delegated save';app.allSetting.subAnnounce='';if (owner) app.allSetting.tgBotToken='browser-updated-token';app.allSetting.ldapPassword='browser-updated-password';},owner);
  let savedBody = null;
  let savedStatus = 0;
  const responsePromise=page.waitForResponse(async r=>{
    if (!new URL(r.url()).pathname.endsWith('/setting/update')) return false;
    savedStatus = r.status();
    try { savedBody = await r.json(); } catch (_) {}
    return true;
  });
  await page.evaluate(()=>app.updateAllSetting());
  const response=await responsePromise;
  const payload=new URLSearchParams(response.request().postData());
  assert.deepEqual([...payload.keys()].sort(),(owner?['ldapPassword','pageSize','subTitle','tgBotToken','timeLocation']:['ldapPassword','pageSize','subTitle','timeLocation']));
  assert.equal(savedStatus,200,'settings save HTTP status must be 200');
  if (savedBody !== null) assert.equal(savedBody.success,true,'settings save must pass the real permission check');
  assert.equal(await page.evaluate(()=>app.saveBtnDisable),true);
  assert.equal(requests.filter(url=>url.endsWith('/setting/all')).length,1);
  await page.reload({waitUntil:'networkidle'});
  await page.waitForFunction(()=>typeof app !== 'undefined' && app.loadingStates && app.loadingStates.fetched);
  assert.equal(await page.evaluate(()=>app.allSetting.pageSize),35);
  assert.equal(await page.evaluate(()=>app.allSetting.timeLocation),'Asia/Tehran');
  assert.equal(await page.evaluate(()=>app.allSetting.subTitle),'Delegated save');
  assert.equal(await page.evaluate(()=>app.allSetting.tgBotToken),owner?'browser-updated-token':'');
  assert.equal(await page.evaluate(()=>app.allSetting.ldapPassword),'browser-updated-password');
  assert.deepEqual(errors,[]);
  console.log('Settings load, save, reload and protected-field preservation passed: '+process.env.SETTINGS_UI_OWNER);
 } finally {await browser.close()}
})().catch(error=>{console.error(error);process.exit(1)});
