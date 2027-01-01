const {chromium}=require('playwright');
(async()=>{
 const browser=await chromium.launch({executablePath:process.env.NODE_UI_CHROME||'/usr/bin/chromium',headless:true,args:['--no-sandbox']});
 try {
  const page=await browser.newPage({viewport:{width:1280,height:900}});page.setDefaultTimeout(10000);
  const errors=[];page.on('pageerror',e=>errors.push(e.message));
  await page.context().addCookies([{url:process.env.ADMIN_UI_URL,name:'lang',value:process.env.NODE_UI_LANG}]);
  await page.goto(process.env.ADMIN_UI_URL,{waitUntil:'networkidle'});
  await page.waitForFunction(()=>app.admins && app.admins.some(u=>u.isPanelOwner));

  // Verify legacy Roles modal was removed from the page.
  if(await page.locator('#admin-role-modal').count()!==0)throw Error('legacy admin-role-modal should be removed');

  await page.evaluate(()=>app.openEdit(app.admins.find(u=>u.isPanelOwner)));
  await page.locator('#admin-modal .ant-modal').waitFor();
  if(!await page.evaluate(()=>adminModal.canDemote && adminModal.admin.permissions.includes('manageNodes') && adminModal.isSelf))throw Error('self-demotion blocked or super-admin node permission missing');
  if(await page.locator('#admin-modal .ant-switch').nth(1).isDisabled())throw Error('owner super-admin switch is disabled');
  if(await page.getByTestId('allow-client-freeze').count()!==0)throw Error('obsolete allow-client-freeze checkbox should be removed');
  await page.evaluate(()=>adminModal.close());

  // Add a delegated admin directly with grouped permissions (no roles).
  await page.evaluate(()=>{app.openAdd();adminModal.admin.username='operator';adminModal.admin.password='browser-role-test-password'});
  await page.locator('#admin-modal .ant-modal').waitFor();
  if(await page.locator('#admin-modal .ant-select').count()!==0)throw Error('legacy role selector should be removed from admin modal');
  for(const slug of ['accessGroups','createGroup','editGroup','deleteGroup']){
   const label=await page.evaluate(slug=>PERMISSION_LABELS[slug],slug);
   if(!label||label===slug)throw Error('missing group permission label '+slug);
   await page.locator('#admin-modal .am-bento-perm-group .ant-checkbox-wrapper').filter({hasText:label}).locator('input').check();
  }
  await page.locator('#admin-modal .am-bento-groups-grid .ant-checkbox-wrapper').filter({hasText:'Admin group A'}).locator('input').check();
  await page.evaluate(()=>{
   adminModal.admin.twoFactorRequired=true;
   adminModal.admin.allowTrustedDevice=true;
   adminModal.admin.telegramAllowed=true;
  });
  const saved=page.waitForResponse(r=>r.url().endsWith('/admins/add'));
  await page.locator('#admin-modal .ant-modal-footer button.ant-btn-primary').click();
  const response=await saved;const payload=new URLSearchParams(response.request().postData());
  if(payload.has('inboundIds')||!payload.has('groupIds'))throw Error('admin form submitted individual inbounds');
  if(payload.get('twoFactorRequired')!=='true')throw Error('twoFactorRequired missing from payload');
  if(payload.get('allowTrustedDevice')!=='true')throw Error('allowTrustedDevice missing from payload');
  if(payload.get('telegramAllowed')!=='true')throw Error('telegramAllowed missing from payload');
  await page.waitForFunction(()=>app.admins.some(u=>u.username==='operator' && u.adminRoleId===0 && u.groupIds.length===1 && u.permissions.includes('accessGroups') && u.twoFactorRequired && u.allowTrustedDevice));

  // Reopen operator in edit mode and confirm direct permissions & flags are restored.
  await page.evaluate(()=>app.openEdit(app.admins.find(u=>u.username==='operator')));
  const adminModalDialog=page.locator('#admin-modal .ant-modal');
  await adminModalDialog.waitFor();
  if(!await page.evaluate(()=>adminModal.admin.twoFactorRequired && adminModal.admin.allowTrustedDevice && adminModal.admin.permissions.includes('accessGroups')))throw Error('direct admin settings were not restored on edit');
  await page.evaluate(()=>{
   adminModal.admin.permissions=['accessInbounds'];
   adminModal.admin.twoFactorRequired=false;
  });
  await page.locator('#admin-modal .ant-modal-footer button.ant-btn-primary').click();
  await page.waitForFunction(()=>app.admins.find(u=>u.username==='operator').permissions.includes('accessInbounds') && !app.admins.find(u=>u.username==='operator').permissions.includes('accessGroups'));

  // Owner self-demotion still keeps administrator management access.
  await page.evaluate(()=>app.openEdit(app.admins.find(u=>u.isPanelOwner)));
  await page.locator('#admin-modal .ant-switch').nth(1).click();
  if(await page.evaluate(()=>adminModal.admin.isSuperAdmin))throw Error('actual switch did not demote owner');
  await page.evaluate(()=>{adminModal.admin.permissions=['manageNodes']});
  await page.locator('#admin-modal .ant-modal-footer button.ant-btn-primary').click();
  await page.waitForFunction(()=>typeof app!=='undefined' && Array.isArray(app.admins) && app.admins.some(u=>u.isPanelOwner && !u.isSuperAdmin));
  if(await page.locator('.bo-rail-item[href$="/panel/admins"]').count()!==1)throw Error('owner lost administrator management after demotion');
  if(errors.length)throw Error(errors.join('\n'));
 }finally{await browser.close()}
})().catch(e=>{console.error(e);process.exit(1)});
