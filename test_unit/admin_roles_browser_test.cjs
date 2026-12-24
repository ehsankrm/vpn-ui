const {chromium}=require('playwright');
(async()=>{
 const browser=await chromium.launch({executablePath:process.env.NODE_UI_CHROME||'/usr/bin/chromium',headless:true,args:['--no-sandbox']});
 try {
  const page=await browser.newPage({viewport:{width:1280,height:900}});page.setDefaultTimeout(10000);
  const errors=[];const adminAddRequests=[];const visibilityRequests=[];page.on('pageerror',e=>errors.push(e.message));page.on('request',req=>{if(req.url().includes('/admins/add'))adminAddRequests.push({url:req.url(),method:req.method(),postData:req.postData()});if(req.url().includes('/quota/dashboard/preferences/'))visibilityRequests.push({event:'request',url:req.url(),method:req.method(),postData:req.postData()})});page.on('response',res=>{if(res.url().includes('/quota/dashboard/preferences/'))visibilityRequests.push({event:'response',url:res.url(),status:res.status(),method:res.request().method()})});page.on('requestfailed',req=>{if(req.url().includes('/admins/add'))adminAddRequests.push({url:req.url(),method:req.method(),failure:req.failure()?.errorText});if(req.url().includes('/quota/dashboard/preferences/'))visibilityRequests.push({event:'requestfailed',url:req.url(),method:req.method(),failure:req.failure()?.errorText})});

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
  let response;try{response=await saved}catch(err){const state=await page.evaluate(()=>({url:location.href,modalVisible:adminModal.visible,loading:adminModal.confirmLoading,username:adminModal.admin.username,roleId:adminModal.admin.adminRoleId,permissions:adminModal.admin.permissions,groups:adminModal.admin.groupIds,buttonDisabled:document.querySelector('#admin-modal .ant-modal-footer .ant-btn-primary')?.disabled,formHtml:document.querySelector('#admin-modal .ant-modal')?.innerHTML.slice(-2500)}));throw Error(err.message+'; adminAddRequests='+JSON.stringify(adminAddRequests)+'; pageErrors='+JSON.stringify(errors)+'; state='+JSON.stringify(state))}const payload=new URLSearchParams(response.request().postData());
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
  await page.waitForFunction(()=>app.quotaVisibilityModal.visible&&!app.quotaVisibilityModal.loading&&app.quotaVisibilityModal.selected.length===6);
  const visibilityDialog=page.locator('#quota-dashboard-visibility-modal .ant-modal');
  await visibilityDialog.waitFor({state:'visible'});
  const visibilityOptions=visibilityDialog.locator('.ant-checkbox-group .ant-checkbox-wrapper');
  await visibilityOptions.first().waitFor({state:'visible'});
  await page.waitForFunction(()=>document.querySelectorAll('#quota-dashboard-visibility-modal .ant-checkbox-group .ant-checkbox-wrapper').length===6);
  if(await visibilityOptions.count()!==6)throw Error('visibility modal must render exactly six categories');
  await visibilityOptions.nth(2).click();
  await page.waitForFunction(()=>app.quotaVisibilityModal.someSelected&&!app.quotaVisibilityModal.allSelected);
  const selectAll=visibilityDialog.locator('.ant-checkbox-wrapper').first();
  if(await selectAll.locator('.ant-checkbox-indeterminate').count()!==1)throw Error('Select All must show its indeterminate state');
  await selectAll.click();
  await page.waitForFunction(()=>app.quotaVisibilityModal.allSelected);
  await selectAll.click();
  await visibilityOptions.nth(0).click();
  await visibilityOptions.nth(2).click();
  await page.waitForFunction(()=>app.quotaVisibilityModal.selected.length===2);
  const visibilitySave=page.waitForResponse(r=>r.url().includes('/quota/dashboard/preferences/')&&r.request().method()==='POST');
  await visibilityDialog.locator('.ant-modal-footer .ant-btn-primary').click();
  let visibilityResponse;try{visibilityResponse=await visibilitySave}catch(error){const state=await page.evaluate(()=>({url:location.href,visible:quotaVisibilityModal.visible,loading:quotaVisibilityModal.loading,userId:quotaVisibilityModal.userId,selected:quotaVisibilityModal.selected,buttonDisabled:document.querySelector('#quota-dashboard-visibility-modal .ant-modal-footer .ant-btn-primary')?.disabled,modalHtml:document.querySelector('#quota-dashboard-visibility-modal .ant-modal')?.innerHTML.slice(-1800)}));throw Error(error.message+'; visibilityRequests='+JSON.stringify(visibilityRequests)+'; pageErrors='+JSON.stringify(errors)+'; state='+JSON.stringify(state))}
  const visibilityEnvelope=await visibilityResponse.json();
  if(!visibilityEnvelope.success)throw Error('visibility preference save failed: '+JSON.stringify(visibilityEnvelope));
  const expectedVisibility={summary:true,consumption:false,clientCapacity:true,limitsSpeed:false,history:false,autoRenew:false};
  if(JSON.stringify(storedVisibility)!==JSON.stringify(expectedVisibility))throw Error('visibility save payload mismatch: '+JSON.stringify(storedVisibility));
  await page.waitForFunction(()=>!app.quotaVisibilityModal.visible);
  await page.evaluate(user=>app.quotaVisibilityModal.show(user.id,user.username),visibilityUser);
  await page.waitForFunction(()=>app.quotaVisibilityModal.visible&&!app.quotaVisibilityModal.loading&&app.quotaVisibilityModal.selected.length===2);
  const restoredDialog=page.locator('.ant-modal:visible').last();
  const restoredOptions=restoredDialog.locator('.ant-checkbox-group .ant-checkbox-wrapper');
  if(!await restoredOptions.nth(0).locator('input').isChecked()||!await restoredOptions.nth(2).locator('input').isChecked())throw Error('saved visibility options were not restored');
  for(const index of [1,3,4,5])if(await restoredOptions.nth(index).locator('input').isChecked())throw Error('disabled visibility option was restored as enabled: '+index);
  await page.evaluate(()=>{app.quotaVisibilityModal.visible=false});
  if(errors.length)throw Error('visibility modal browser errors: '+errors.join('\n'));
  await page.waitForFunction(()=>app.representativeRoles && app.representativeRoles.length===1);
  const conversionTarget=await page.evaluate(()=>app.admins.find(u=>u.username==='operator'));
  if(!conversionTarget)throw Error('administrator conversion browser fixture is missing');
  const conversionRow=page.locator('.ant-table-row').filter({hasText:'operator'}).last();
  await conversionRow.locator('.anticon-more').click();
  const conversionAction=page.getByTestId('convert-admin-to-representative');
  await conversionAction.waitFor({state:'visible'});
  await conversionAction.click();
  const conversionDialog=page.locator('.ant-modal:visible').last();
  await conversionDialog.waitFor({state:'visible'});
  const conversionDialogText=await conversionDialog.innerText();
  if(!conversionDialogText.includes('Browser conversion role'))throw Error('representative role was not offered in the conversion confirmation');
  // Ant Design Modal.confirm renders its action buttons in ant-modal-confirm-btns.
  const conversionConfirm=conversionDialog.locator('.ant-modal-confirm-btns button.ant-btn-primary');
  await conversionConfirm.waitFor({state:'visible'});
  await conversionConfirm.click();
  await page.waitForFunction(()=>!app.admins.some(u=>u.username==='operator'));
  if(errors.length)throw Error('admin conversion browser errors: '+errors.join('\\n'));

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
