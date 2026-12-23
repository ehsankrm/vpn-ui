const {chromium}=require('playwright');
(async()=>{
 const browser=await chromium.launch({executablePath:process.env.NODE_UI_CHROME||'/usr/bin/chromium',headless:true,args:['--no-sandbox']});
 try {
  const page=await browser.newPage({viewport:{width:1280,height:900}});page.setDefaultTimeout(10000);
  const errors=[];page.on('pageerror',e=>errors.push(e.message));

  const visibilityKeys=['summary','consumption','clientCapacity','limitsSpeed','history','autoRenew'];
  let storedVisibility=Object.fromEntries(visibilityKeys.map(key=>[key,true]));
  await page.route('**/quota/dashboard/preferences/*',async route=>{
   const request=route.request();
   if(request.method()==='GET'){
    return route.fulfill({status:200,contentType:'application/json',body:JSON.stringify({success:true,obj:storedVisibility})});
   }
   const raw=request.postData()||'';
   let posted;
   try{posted=JSON.parse(raw)}catch{posted=Object.fromEntries(new URLSearchParams(raw));}
   storedVisibility=Object.fromEntries(visibilityKeys.map(key=>[key,posted[key]===true||posted[key]==='true']));
   return route.fulfill({status:200,contentType:'application/json',body:JSON.stringify({success:true,obj:storedVisibility})});
  });

  await page.context().addCookies([{url:process.env.ADMIN_UI_URL,name:'lang',value:process.env.NODE_UI_LANG}]);
  await page.goto(process.env.ADMIN_UI_URL,{waitUntil:'networkidle'});
  await page.waitForFunction(()=>app.admins && app.admins.some(u=>u.isPanelOwner));
  await page.evaluate(()=>app.openEdit(app.admins.find(u=>u.isPanelOwner)));
  await page.locator('#admin-modal .ant-modal').waitFor();
  if(!await page.evaluate(()=>adminModal.canDemote && adminModal.admin.permissions.includes('manageNodes') && adminModal.isSelf))throw Error('self-demotion blocked or super-admin node permission missing');
  if(await page.locator('#admin-modal .ant-switch').nth(1).isDisabled())throw Error('owner super-admin switch is disabled');
  await page.evaluate(()=>adminModal.close());
  await page.evaluate(()=>app.openRole());await page.locator('#admin-role-modal .ant-modal').waitFor();
  await page.evaluate(()=>{app.roleModal.name='Location operator';app.roleModal.permissions=['manageNodes']});
  for(const slug of ['accessGroups','createGroup','editGroup','deleteGroup']){
   const label=await page.evaluate(slug=>PERMISSION_LABELS[slug],slug);
   if(!label||label===slug)throw Error('missing group permission label '+slug);
   await page.locator('#admin-role-modal .ant-checkbox-wrapper').filter({hasText:label}).locator('input').check();
  }
  await page.locator('#admin-role-modal .ant-modal-footer button.ant-btn-primary').click();
  await page.waitForFunction(()=>app.roles.length===1);
  await page.evaluate(()=>{app.openAdd();adminModal.admin.username='operator';adminModal.admin.password='browser-role-test-password'});
  await page.locator('#admin-modal .ant-select').click();
  await page.locator('.ant-select-dropdown:visible .ant-select-dropdown-menu-item').filter({hasText:'Location operator'}).click();
  if(!await page.evaluate(()=>adminModal.admin.permissions.includes('manageNodes')))throw Error('role selection did not inherit permissions');
  await page.locator('#admin-modal .ant-checkbox-wrapper').filter({hasText:'Admin group A'}).locator('input').check();
  await page.getByTestId('allow-client-freeze').locator('input').check();
  const saved=page.waitForResponse(r=>r.url().endsWith('/admins/add'));

  await page.locator('#admin-modal .ant-modal-footer button.ant-btn-primary').click();
  const response=await saved;const payload=new URLSearchParams(response.request().postData());
  if(payload.has('inboundIds')||!payload.has('groupIds'))throw Error('admin form submitted individual inbounds');
  if(payload.get('allowFreezeClient')!=='true')throw Error('per-admin freeze grant missing');
  await page.waitForFunction(()=>app.admins.some(u=>u.username==='operator' && u.adminRoleName==='Location operator' && u.groupIds.length===1 && u.permissions.includes('accessGroups')));

  await page.evaluate(async()=>{await app.loadRoles()});
  if(!await page.evaluate(()=>app.roles[0].adminCount===1))throw Error('role membership count missing');
  const refusal=await page.evaluate(async()=>await HttpUtil.post('/panel/admins/roles/delete/'+app.roles[0].id));
  if(refusal.success)throw Error('assigned role was deleted');
  await page.evaluate(()=>{app.openRole(app.roles[0]);app.roleModal.permissions=['accessInbounds']});
  const roleUpdateResponse=page.waitForResponse(r=>r.url().includes('/panel/admins/roles/update/'));
  const adminsReloadResponse=page.waitForResponse(r=>r.url().endsWith('/panel/admins/list'));
  await page.locator('#admin-role-modal .ant-modal-footer button.ant-btn-primary').click();
  const roleUpdateBody=await (await roleUpdateResponse).json();
  if(!roleUpdateBody.success)throw Error('role update failed: '+JSON.stringify(roleUpdateBody));
  const refreshedAdmins=await (await adminsReloadResponse).json();
  const refreshedOperator=(refreshedAdmins.obj||[]).find(u=>u.username==='operator');
  if(!refreshedOperator || !refreshedOperator.permissions.includes('accessInbounds') || refreshedOperator.permissions.includes('manageNodes'))throw Error('role update response did not refresh effective admin permissions: '+JSON.stringify(refreshedOperator));
  await page.waitForFunction(()=>app.admins.find(u=>u.username==='operator').permissions.includes('accessInbounds') && !app.admins.find(u=>u.username==='operator').permissions.includes('manageNodes'));
  await page.evaluate(()=>app.openEdit(app.admins.find(u=>u.username==='operator')));
  const adminModalDialog=page.locator('#admin-modal .ant-modal');
  await adminModalDialog.waitFor();
  if (!await adminModalDialog.getByTestId('allow-client-freeze').locator('input').isChecked()) throw Error('freeze grant was not restored for the role-based admin');
  for(const ultra of [false,true]){
   const colors=await adminModalDialog.evaluate((dialog,ultra)=>{
    if(themeSwitcher.isUltra!==ultra)themeSwitcher.toggleUltra();
    const settingsGray=getComputedStyle(dialog.querySelector('.ant-form-item-label > label')).color;
    const controls=['.ant-checkbox-disabled + span','.ant-checkbox:not(.ant-checkbox-disabled) + span','.ant-form-item p'];
    return {settingsGray,labels:controls.map(selector=>getComputedStyle(dialog.querySelector(selector)).color)};
   },ultra);
   if(colors.labels.some(color=>color!==colors.settingsGray))throw Error('Admin access labels do not match the settings gray: '+JSON.stringify(colors));
  }
  await page.evaluate(()=>{themeSwitcher.toggleUltra();adminModal.admin.adminRoleId=0});
  await page.locator('#admin-modal .ant-modal-footer button.ant-btn-primary').click();
  await page.waitForFunction(()=>app.admins.find(u=>u.username==='operator').adminRoleId===0);
  await page.evaluate(async()=>{await app.loadRoles();await HttpUtil.post('/panel/admins/roles/delete/'+app.roles[0].id);await app.loadRoles()});
  await page.waitForFunction(()=>app.roles.length===0);

  // Exercise the real shared visibility modal in Chromium. The API is intercepted
  // here because the controller's persistence and authorization are covered by
  // TestQuotaDashboardVisibilityPreferencesEnforcedAtAPI.
  const visibilityUser=await page.evaluate(()=>app.admins.find(u=>u.username==='operator'));
  if(!visibilityUser)throw Error('visibility fixture administrator is missing');
  await page.evaluate(user=>app.quotaVisibilityModal.show(user.id,user.username),visibilityUser);
  await page.waitForFunction(()=>app.quotaVisibilityModal.visible&&app.quotaVisibilityModal.selected.length===6);
  const visibilityDialog=page.locator('.ant-modal:visible').last();
  // Ant Design Vue renders the group as checkbox wrappers inside the modal body;
  // the group component itself does not consistently retain its source class.
  // Include Select All in the DOM count, then address the six category wrappers
  // by their stable rendered order (the first wrapper is Select All).
  const visibilityCheckboxes=visibilityDialog.locator('.ant-modal-body .ant-checkbox-wrapper');
  if(await visibilityCheckboxes.count()!==7)throw Error('visibility modal must render Select All plus six categories; rendered wrappers='+await visibilityCheckboxes.count()+'; items='+JSON.stringify(await page.evaluate(()=>app.quotaVisibilityModal.items.map(x=>x.key)))+'; body='+await visibilityDialog.locator('.ant-modal-body').innerText());
  const selectAll=visibilityCheckboxes.nth(0);
  const visibilityOptions=visibilityCheckboxes;
  await visibilityOptions.nth(3).click();
  await page.waitForFunction(()=>app.quotaVisibilityModal.someSelected&&!app.quotaVisibilityModal.allSelected);
  if(await selectAll.locator('.ant-checkbox-indeterminate').count()!==1)throw Error('Select All must show its indeterminate state');
  await selectAll.click();
  await page.waitForFunction(()=>app.quotaVisibilityModal.allSelected);
  await selectAll.click();
  await visibilityOptions.nth(1).click();
  await visibilityOptions.nth(3).click();
  await page.waitForFunction(()=>app.quotaVisibilityModal.selected.length===2);
  const visibilitySave=page.waitForResponse(r=>r.url().includes('/quota/dashboard/preferences/')&&r.request().method()==='POST');
  await visibilityDialog.locator('.ant-modal-footer .ant-btn-primary').click();
  const visibilityResponse=await visibilitySave;
  const visibilityEnvelope=await visibilityResponse.json();
  if(!visibilityEnvelope.success)throw Error('visibility preference save failed: '+JSON.stringify(visibilityEnvelope));
  const expectedVisibility={summary:true,consumption:false,clientCapacity:true,limitsSpeed:false,history:false,autoRenew:false};
  if(JSON.stringify(storedVisibility)!==JSON.stringify(expectedVisibility))throw Error('visibility save payload mismatch: '+JSON.stringify(storedVisibility));
  await page.waitForFunction(()=>!app.quotaVisibilityModal.visible);
  await page.evaluate(user=>app.quotaVisibilityModal.show(user.id,user.username),visibilityUser);
  await page.waitForFunction(()=>app.quotaVisibilityModal.visible&&app.quotaVisibilityModal.selected.length===2);
  const restoredDialog=page.locator('.ant-modal:visible').last();
  const restoredOptions=restoredDialog.locator('.ant-modal-body .ant-checkbox-wrapper');
  if(await restoredOptions.count()!==7)throw Error('restored visibility modal must render Select All plus six categories');
  if(!await restoredOptions.nth(1).locator('input').isChecked()||!await restoredOptions.nth(3).locator('input').isChecked())throw Error('saved visibility options were not restored');
  for(const index of [2,4,5,6])if(await restoredOptions.nth(index).locator('input').isChecked())throw Error('disabled visibility option was restored as enabled: '+index);
  await page.evaluate(()=>{app.quotaVisibilityModal.visible=false});
  if(errors.length)throw Error('visibility modal browser errors: '+errors.join('\n'));
  await page.evaluate(()=>app.openEdit(app.admins.find(u=>u.isPanelOwner)));
  await page.locator('#admin-modal .ant-switch').nth(1).click();
  if(await page.evaluate(()=>adminModal.admin.isSuperAdmin))throw Error('actual switch did not demote owner');
  await page.evaluate(()=>{adminModal.admin.permissions=['manageNodes']});
  await page.locator('#admin-modal .ant-modal-footer button.ant-btn-primary').click();
  await page.waitForFunction(()=>typeof app!=='undefined' && Array.isArray(app.admins) && app.admins.some(u=>u.isPanelOwner && !u.isSuperAdmin));
  if(await page.locator('.bo-rail-item[href$="/panel/admins"]').count()!==1)throw Error('owner lost administrator management after demotion');
  await page.evaluate(()=>app.openRole());await page.locator('#admin-role-modal .ant-modal').waitFor();
  if(errors.length)throw Error(errors.join('\n'));
 }finally{await browser.close()}
})().catch(e=>{console.error(e);process.exit(1)});
