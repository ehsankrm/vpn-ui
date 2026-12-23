'use strict';
const assert=require('node:assert/strict');
const {chromium}=require('playwright');
(async()=>{
 const browser=await chromium.launch({headless:true,executablePath:process.env.NODE_UI_CHROME||'/usr/bin/chromium',args:['--no-sandbox']});
 try {
  const page=await browser.newPage({viewport:{width:1280,height:900}});page.setDefaultTimeout(15000);
  const errors=[];page.on('pageerror',e=>errors.push(String(e)));
  await page.goto(process.env.GROUPS_URL,{waitUntil:'networkidle'});
  await page.waitForFunction(()=>typeof app!=='undefined'&&Array.isArray(app.groups)&&app.groups.length===3);
  await page.getByText('Original backup group',{exact:true}).waitFor();
  await page.getByText('PasarGuard #27',{exact:true}).waitFor();
  await page.evaluate(()=>{if(!document.body.classList.contains('dark')) themeSwitcher.toggleTheme();});
  await page.waitForFunction(()=>document.body.classList.contains('dark'));
  assert.ok(await page.locator('.bo-group-details').first().evaluate(details=>{
   const reference=document.createElement('span');reference.style.color='var(--text-2)';details.append(reference);
   return getComputedStyle(details.querySelector('b')).color===getComputedStyle(reference).color;
  }),'group details use the theme gray in dark mode');
  await page.evaluate(()=>app.edit(app.groups[0]));
  await page.locator('.ant-modal:visible input').first().fill('Shared group');
  // Use the real Ant Select to include the second inbound.
  await page.locator('.ant-modal:visible .ant-select-selection').click();
  await page.locator('.ant-select-dropdown-menu-item').filter({hasText:'Second inbound'}).click();
  await page.keyboard.press('Escape');
  const saved=page.waitForResponse(r=>r.url().endsWith('/groups/save'));
  await page.locator('.ant-modal:visible .ant-modal-footer .ant-btn-primary').click();
  assert.equal((await(await saved).json()).success,true);
  await page.waitForFunction(()=>!app.form.visible&&app.groups[0].name==='Shared group'&&app.groups[0].inboundIds.length===2);
  const base=process.env.GROUPS_URL.replace(/panel\/groups$/,'');
  assert.ok((await page.title()).startsWith('برند Nava & Friends'));
  assert.match(await page.locator('.bo-rail-brand').innerText(), /برند Nava & Friends/);
  const list=await page.evaluate(async base=>(await(await fetch(base+'panel/api/clients/list')).json()).obj,base);
  const original=list.rows.find(x=>x.email==='existing-user');assert.equal(original.memberships.length,2);assert.equal(original.groupIds.length,1);
  await page.goto(base+'panel/clients',{waitUntil:'networkidle'});
  await page.waitForFunction(()=>typeof app!=='undefined'&&Array.isArray(app.clients)&&app.clients.some(x=>x.email==='existing-user')&&app.assignable.length===3);
  await page.evaluate(()=>app.openAdd());
  await page.locator('#client-membership-modal .ant-modal').waitFor();
  await page.locator('#client-membership-modal input').first().fill('new-group-user');
  const durationUnit=page.locator('#client-membership-modal .bo-cf-duration-unit');
  assert.equal(await page.evaluate(()=>clientMembershipModal.durationUnit),'days');
  await page.evaluate(()=>clientMembershipModal.setDays(2));
  for (const [index, unit, days] of [[2,'years',730],[1,'months',60]]) {
   await durationUnit.locator('.ant-select-selection').click();
   await page.locator('.ant-select-dropdown:visible .ant-select-dropdown-menu-item').nth(index).click();
   assert.deepEqual(await page.evaluate(()=>[clientMembershipModal.durationUnit,clientMembershipModal.durationDays]),[unit,days]);
  }
  await page.evaluate(()=>clientMembershipModal.tab='inbounds');
  const choice=page.locator('#client-membership-modal .bo-cf-ib').filter({hasText:'Shared group'});
  await choice.locator('input[type=checkbox]').check();
  assert.equal(await page.evaluate(()=>clientMembershipModal.selected.length),2);
  assert.equal(await page.locator('#client-membership-modal .bo-cf-ib').count(),3);
  const created=page.waitForResponse(r=>r.url().endsWith('/inbounds/saveAccount'));
  await page.locator('#client-membership-modal .ant-modal-footer .ant-btn-primary').click();
  const response=await(await created).json();assert.equal(response.success,true,JSON.stringify(response));
  await page.waitForFunction(()=>!clientMembershipModal.visible);
  await page.reload({waitUntil:'networkidle'});
  await page.waitForFunction(()=>Array.isArray(app.clients)&&app.clients.some(x=>x.email==='new-group-user'&&x.memberships.length===2&&x.groupIds.length===1));
  assert.equal(await page.evaluate(()=>app.clients.find(x=>x.email==='new-group-user').renewalDuration),60*86400000);
  await page.setViewportSize({width:390,height:844});
  const renewalBadge=page.getByRole('row').filter({hasText:'new-group-user'}).locator('.bo-renew-status');
  await renewalBadge.locator('.bo-renew-ring').click();
  const renewalDialog=page.locator('#client-auto-renew-modal .ant-modal');
  await renewalDialog.waitFor();
  await renewalDialog.getByRole('switch').click();
  const inputs=renewalDialog.locator('.bo-cf-renew-plan input');
  await inputs.nth(0).fill('1.5');
  await inputs.nth(1).fill('7');
  await inputs.nth(2).fill('1');
  const renewalSaved=page.waitForResponse(r=>r.url().endsWith('/inbounds/autoRenewClient/new-group-user'));
  await renewalDialog.locator('.ant-modal-footer .ant-btn-primary').click();
  assert.equal((await(await renewalSaved).json()).success,true);
  await renewalDialog.waitFor({state:'hidden'});
  assert.equal(await renewalBadge.locator('bdi').innerText(),'1');
  await page.setViewportSize({width:1280,height:900});
  for (const enable of [false,true]) {
   const saved=page.waitForResponse(r=>r.url().endsWith('/inbounds/setAccountStatus'));
   await page.evaluate(enable=>app.toggleEnable(app.clients.find(x=>x.email==='new-group-user'),enable),enable);
   const response=await(await saved).json();assert.equal(response.success,true,JSON.stringify(response));
   await page.waitForFunction(enable=>app.clients.some(x=>x.email==='new-group-user'&&x.enable===enable&&x.memberships.length===2&&x.groupIds.length===1),enable);
  }
  await page.request.post(base+'fixtures/traffic');
  await page.reload({waitUntil:'networkidle'});
  await page.waitForFunction(()=>app.clients.some(x=>x.email==='new-group-user'&&x.up===1024&&x.down===2048));
  await page.setViewportSize({width:390,height:844});
  await page.evaluate(()=>app.openEdit(app.clients.find(x=>x.email==='new-group-user')));
  const edit=page.locator('#client-membership-modal .ant-modal');await edit.waitFor();
  assert.deepEqual(await page.evaluate(()=>[clientAutoRenew.enabled,clientAutoRenew.limit,clientAutoRenew.quotaGB]),[true,1,'1.5']);
  await edit.locator('.bo-cf-renew-plan input').nth(2).fill('3');
  const mainEditRenewal=page.waitForResponse(r=>r.url().endsWith('/inbounds/autoRenewClient/new-group-user'));
  await edit.locator('.ant-modal-footer .ant-btn-primary').click();
  const savedRenewal=await(await mainEditRenewal).json();
  assert.equal(savedRenewal.obj.autoRenewLimit,3);
  assert.equal(savedRenewal.obj.autoRenewCount,0);
  await edit.waitFor({state:'hidden'});
  await page.reload({waitUntil:'networkidle'});
  await page.waitForFunction(()=>app.clients.some(x=>x.email==='new-group-user'&&x.autoRenew&&x.autoRenewLimit===3));
  await page.evaluate(()=>app.openEdit(app.clients.find(x=>x.email==='new-group-user')));
  await edit.waitFor();
  const bounds=await edit.boundingBox(), button=await edit.getByTestId('client-edit-reset-traffic').boundingBox();
  assert.ok(button&&button.x>=bounds.x&&button.x+button.width<=bounds.x+bounds.width,'reset button fits the mobile edit form');
  assert.ok(await durationUnit.evaluate(unit=>{
   const row=unit.parentElement;
   const bounds=row.getBoundingClientRect();
   return [...row.querySelectorAll('.ant-input-number, .bo-cf-duration-unit, .bo-cf-iconbtn')].every(element=>{
    const box=element.getBoundingClientRect();
    return box.left>=bounds.left-1&&box.right<=bounds.right+1;
   });
  }),'duration input, unit and calendar fit the mobile form');
  await page.evaluate(()=>{clientMembershipModal.totalGb=17;clientMembershipModal.client.email='unsaved-name';});
  let resets=0;page.on('request',r=>{if(r.url().includes('/resetClientTraffic/'))resets++;});
  await edit.getByTestId('client-edit-reset-traffic').click();
  const confirm=page.locator('.ant-modal-confirm .ant-modal-content');await confirm.waitFor();
  await confirm.locator('.ant-modal-confirm-btns button').first().click();
  assert.equal(resets,0,'cancelling the confirmation must not reset anything');
  await edit.getByTestId('client-edit-reset-traffic').click();await confirm.waitFor();
  const reset=page.waitForResponse(r=>r.url().endsWith('/resetClientTraffic/new-group-user'));
  await confirm.locator('.ant-modal-confirm-btns .ant-btn-primary').click();
  assert.equal((await(await reset).json()).success,true);
  await page.waitForFunction(()=>!clientMembershipModal.resettingTraffic&&app.clients.some(x=>x.email==='new-group-user'&&x.up===0&&x.down===0));
  assert.equal(resets,1,'one account reset across all memberships');
  assert.equal(await edit.isVisible(),true,'reset keeps the edit form open');
  assert.deepEqual(await page.evaluate(()=>[clientMembershipModal.totalGb,clientMembershipModal.client.email]),[17,'unsaved-name'],'reset preserves unsaved edits');
  await page.evaluate(()=>clientMembershipModal.close());
  await page.setViewportSize({width:1280,height:900});
  const ownership=await page.request.post(base+'fixtures/representative');assert.equal(ownership.ok(),true);
  for (const actor of ['delegate','representative']) {
   await page.setExtraHTTPHeaders({'X-Test-Actor':actor});
   await page.reload({waitUntil:'networkidle'});
   await page.waitForFunction(()=>Array.isArray(app.clients)&&app.clients.some(x=>x.email==='new-group-user'));
   for (const enable of [false,true]) {
    const saved=page.waitForResponse(r=>r.url().endsWith('/inbounds/setAccountStatus'));
    await page.evaluate(enable=>app.toggleEnable(app.clients.find(x=>x.email==='new-group-user'),enable),enable);
    const response=await(await saved).json();assert.equal(response.success,true,JSON.stringify({actor,response}));
    await page.waitForFunction(enable=>app.clients.some(x=>x.email==='new-group-user'&&x.enable===enable&&x.memberships.length===2&&x.groupIds.length===1),enable);
   }
  }
  await page.setExtraHTTPHeaders({});
  await page.reload({waitUntil:'networkidle'});
  for (const [source,destination,membershipCount] of [
   ['Shared group','Original backup group',0],
   ['Original backup group','Shared group',2],
  ]) {
   await page.getByTestId('group-bulk-operations').click();
   const modal=page.locator('#bulk-ops-modal .ant-modal');
   const apply=modal.locator('.ant-modal-footer .ant-btn-primary');
   await modal.getByTestId('bulk-source-group').waitFor();
   await modal.locator('.ant-modal-footer .ant-btn-primary:disabled').waitFor();
   await modal.getByTestId('bulk-source-group').locator('.ant-select-selection').click();
   await page.locator('.ant-select-dropdown:visible .ant-select-dropdown-menu-item').getByText(source,{exact:true}).click();
   await page.locator('.ant-select-dropdown:visible').waitFor({state:'hidden'});
   await modal.getByTestId('bulk-destination-group').locator('.ant-select-selection').click();
   await page.locator('.ant-select-dropdown:visible .ant-select-dropdown-menu-item').getByText(destination,{exact:true}).click();
   const moved=page.waitForResponse(r=>r.url().endsWith('/inbounds/bulkMembership'));
   await apply.click();
   const result=await(await moved).json();
   assert.equal(result.success,true,JSON.stringify(result));
   assert.equal(result.obj.applied,2);
   const inspectMemberships=async()=>page.evaluate(async base=>{
    const emails=['existing-user','new-group-user'];
    const pick=rows=>emails.map(email=>{
     const row=(rows||[]).find(item=>item.email===email);
     return row?{email:row.email,memberships:row.memberships,groupIds:row.groupIds}:null;
    });
    const apiResponse=await(await fetch(base+'panel/api/clients/list')).json();
    return {ui:pick(app.clients),api:pick(apiResponse.obj&&apiResponse.obj.rows)};
   },base);
   try {
    await page.waitForFunction(count=>['existing-user','new-group-user'].every(email=>
     app.clients.some(row=>row.email===email&&((Array.isArray(row.memberships)?row.memberships.length:0)===count)&&Array.isArray(row.groupIds)&&row.groupIds.length===1)),membershipCount);
   } catch(error) {
    const snapshot=await inspectMemberships();
    throw new Error('bulk move membership state mismatch after '+source+' -> '+destination+
     ' (expected '+membershipCount+'): '+JSON.stringify(snapshot)+'; '+error.message);
   }
   const snapshot=await inspectMemberships();
   for(const rows of [snapshot.ui,snapshot.api]) {
    assert.ok(rows.every(row=>row&&((Array.isArray(row.memberships)?row.memberships.length:0)===membershipCount)&&Array.isArray(row.groupIds)&&row.groupIds.length===1),
     'bulk move must refresh both browser state and API membership data: '+JSON.stringify(snapshot));
   }
  }
  const hostile="<b>[[constructor.constructor('window.brandExecuted=1')()]]</b>";
  await page.request.post(base+'fixtures/brand',{form:{brandName:hostile}});
  await page.setExtraHTTPHeaders({'X-Test-Actor':'anonymous'});
  await page.goto(base,{waitUntil:'networkidle'});
  assert.equal(await page.locator('.lgt-brand').innerText(),'['+hostile+']');
  assert.equal(await page.evaluate(()=>window.brandExecuted),undefined,'brand text cannot execute HTML or Vue expressions');
  assert.ok((await page.title()).startsWith(hostile));
  assert.deepEqual(errors,[]);
  console.log('Group membership and account controls passed; mobile edit-form reset preserves drafts and lifetime usage; custom branding renders safely in English and Persian.');
 } finally {await browser.close()}
})().catch(e=>{console.error(e);process.exit(1)});
