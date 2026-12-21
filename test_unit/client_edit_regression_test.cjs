const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const source = fs.readFileSync('web/html/modals/client_membership_modal.html', 'utf8');
function method(name) {
  const start = source.indexOf('    ' + name);
  assert.ok(start >= 0);
  const end = source.indexOf('\n    },', start);
  return vm.runInNewContext('({' + source.slice(start, end) + '\n}})');
}
const quota = method('get quotaBytes()');
const getter = Object.getOwnPropertyDescriptor(quota, 'quotaBytes').get;
const unit = method('setQuotaUnit(unit)');
const state = { totalGb: 100, quotaUnit: 'MB' };
Object.defineProperty(state, 'quotaBytes', {get: getter});
assert.equal(state.quotaBytes, 104857600);
unit.setQuotaUnit.call(state, 'GB');
assert.equal(state.quotaBytes, 104857600);
unit.setQuotaUnit.call(state, 'MB');
assert.equal(state.totalGb, 100);
state.totalGb = 0.5;
assert.equal(state.quotaBytes, 524288);
assert.ok(!source.includes('Math.round(row.totalGB / 1073741824)'));
assert.ok(!/client.email"\s*:disabled/.test(source));
const info = fs.readFileSync('web/html/modals/account_info_modal.html', 'utf8');
const start = info.indexOf('      onlineProtocols() {');
const end = info.indexOf('\n      },', start);
const online = vm.runInNewContext('({' + info.slice(start, end) + '\n}})');
const protocols = online.onlineProtocols.call({row:{},app:{membershipOnline:(r)=>r.id===2},memberships:[{record:{id:1,protocol:'vless'},client:{email:'a'}},{record:{id:2,protocol:'trojan'},client:{email:'a'}}]});
assert.equal(JSON.stringify(protocols), '["trojan"]');
console.log('Client quota round trips, editable identity, and online protocol evidence passed');

const speed = {limitDown:'12345',limitDownUnit:'KB/s', ...method('speedFactor(unit)'), ...method('setSpeedUnit(field, unit)'), ...method('postedSpeed(field)')};
for (const unit of ['Mbps','MB/s','KB/s']) {
  speed.setSpeedUnit('limitDown',unit);
  assert.equal(speed.postedSpeed('limitDown'),12345);
}
speed.limitDown='10'; speed.limitDownUnit='Mbps';
assert.equal(speed.postedSpeed('limitDown'),1220.703125);
speed.limitDown='20'; speed.limitDownUnit='MB/s';
assert.equal(speed.postedSpeed('limitDown'),20480,
  '20 MB/s must map to 20 * 1024 canonical KB/s');
speed.setSpeedUnit('limitDown','KB/s');
assert.equal(speed.limitDown,'20480','changing from MB/s to KB/s preserves the canonical rate');
speed.setSpeedUnit('limitDown','MB/s');
assert.equal(speed.limitDown,'20','changing back to MB/s restores the displayed value');
speed.limitDown='0'; assert.equal(speed.postedSpeed('limitDown'),0);
speed.limitDown=''; assert.equal(speed.postedSpeed('limitDown'),null);
speed.limitDownUnit='Mbps';
speed.limitDown='0.0001'; assert.equal(speed.postedSpeed('limitDown'),0.01220703125);
speed.limitDown='-0.0001'; assert.equal(speed.postedSpeed('limitDown'),-0.01220703125);
speed.limitDown='invalid'; assert.equal(speed.postedSpeed('limitDown'),'invalid');
console.log('Speed units preserve limits, inheritance and unlimited state');

// Saving a 30-day package must carry its full period; displaying seven days
// remaining on an ordinary edit must not overwrite it with seven.
const entryFor = method('entryFor(protocol, email, inboundId)').entryFor;
const durationDays = Object.getOwnPropertyDescriptor(method('get durationDays()'), 'durationDays');
const renewalForm = {
  client:{id:'keep-uuid',password:'keep-password',enable:true}, storedBy:{}, fairUse:{enabled:false},
  isEdit:false,daysTouched:false,days:30,durationUnit:'days',quotaBytes:10737418240,
  postedExpiry:()=>Date.now()+30*86400000,postedSpeed:()=>null,postedLimit:()=>null,
};
Object.defineProperty(renewalForm, 'durationDays', durationDays);
assert.equal(entryFor.call(renewalForm,'vless','customer',1).renewalDuration,30*86400000);
for (const [unit, days] of [['months', 60], ['years', 730]]) {
  renewalForm.days = 2;
  renewalForm.durationUnit = unit;
  assert.equal(entryFor.call(renewalForm,'vless','customer',1).renewalDuration,days*86400000);
}
renewalForm.durationUnit = 'days';
renewalForm.isEdit=true;renewalForm.days=7;
assert.equal(entryFor.call(renewalForm,'vless','customer',1).renewalDuration,undefined);
renewalForm.daysTouched=true;
assert.equal(entryFor.call(renewalForm,'vless','customer',1).renewalDuration,7*86400000);
renewalForm.days=0;
assert.equal(entryFor.call(renewalForm,'vless','customer',1).renewalDuration,0);
console.log('Package duration is stored on create and explicit edits, never replaced by remaining days');

const fairUnitMethods = {
  ...method('fairUseMbpsPerUnit(unit)'),
  ...method('fairUseFromStored(value, unit)'),
  ...method('setFairUseUnit(direction, unit)'),
  ...method('postedFairUseRate(value, unit)'),
};
const fairUnitState = {
  fairUse: {down:1, up:2, downUnit:'MB/s', upUnit:'Mbps'},
  ...fairUnitMethods,
};
const oneMBpsStored = fairUnitState.postedFairUseRate(1, 'MB/s');
assert.equal(oneMBpsStored, 8 * 1000000 / 8192);
assert.equal(oneMBpsStored * 1024, 1000000,
  '1 MB/s must be applied as exactly 1,000,000 bytes per second');
assert.equal(fairUnitState.postedFairUseRate(5, 'MB/s') * 1024, 5000000);
assert.equal(fairUnitState.postedFairUseRate(12.5, 'MB/s') * 1024, 12500000);
assert.equal(fairUnitState.postedFairUseRate(8, 'Mbps'), oneMBpsStored,
  '1 MB/s must be exactly 8 Mbps');
assert.equal(fairUnitState.fairUseFromStored(oneMBpsStored, 'MB/s'), 1,
  'saved MB/s value must reopen in the same unit');
assert.equal(fairUnitState.fairUseFromStored(4 * 1000000 / 8192, 'Mbps'), 4,
  'legacy Fair Usage records without unit metadata default to Mbps');
fairUnitState.setFairUseUnit('down', 'Mbps');
assert.equal(fairUnitState.fairUse.down, 8,
  'changing display unit must preserve the actual rate');
assert.equal(fairUnitState.postedFairUseRate(fairUnitState.fairUse.down, 'Mbps'), oneMBpsStored);
fairUnitState.setFairUseUnit('up', 'MB/s');
assert.equal(fairUnitState.fairUse.up, 0.25,
  'upload unit conversion must remain independent from download');
assert.equal(fairUnitState.postedFairUseRate(5, 'MB/s'), fairUnitState.postedFairUseRate(40, 'Mbps'));
assert.equal(fairUnitState.postedFairUseRate(12.5, 'MB/s'), fairUnitState.postedFairUseRate(100, 'Mbps'),
  '12.5 MB/s must be exactly 100 Mbps');
assert.equal(fairUnitState.postedFairUseRate(1000, 'KB/s'), 1000 * 0.008 * 1000000 / 8192);

const disabledFairUse = entryFor.call(renewalForm, 'vless', 'customer', 1);
assert.equal(disabledFairUse.fairUse, null);
renewalForm.quotaBytes = 0;
renewalForm.fairUse = {enabled:true, threshold:5, down:5, up:40, downUnit:'MB/s', upUnit:'Mbps', showOnSub:true};
renewalForm.fairUseMbpsPerUnit = fairUnitMethods.fairUseMbpsPerUnit;
renewalForm.postedFairUseRate = fairUnitMethods.postedFairUseRate;
const fairUse = entryFor.call(renewalForm, 'vless', 'customer', 1).fairUse;
assert.equal(fairUse.thresholdBytes, 5 * 1073741824);
assert.equal(fairUse.downKBps, 5 * 8 * 1000000 / 8192);
assert.equal(fairUse.upKBps, 40 * 1000000 / 8192);
assert.equal(fairUse.downUnit, 'MB/s');
assert.equal(fairUse.upUnit, 'Mbps');
assert.equal(fairUse.showOnSub, true);
console.log('Fair-use unit conversion, independent rates, persistence metadata and legacy Mbps defaults passed');
const fairUseMarkup = source.slice(source.indexOf('fairUse.enabled">'), source.indexOf('fairUse.showOnSub'));
assert.ok((fairUseMarkup.match(/:xs="24"/g) || []).length >= 2, 'download and upload controls must each stack on narrow screens');
assert.ok(fairUseMarkup.includes('<a-col :span="24">'), 'the threshold control must remain full width at every breakpoint');
assert.ok(fairUseMarkup.includes("setFairUseUnit('down', unit)") && fairUseMarkup.includes("setFairUseUnit('up', unit)"),
  'download and upload need independent unit selectors');
assert.ok(fairUseMarkup.includes('value="MB/s"') && fairUseMarkup.includes('value="Mbps"'));
assert.ok((fairUseMarkup.match(/class="bo-cf-field"/g) || []).length >= 3,
  'Fair Usage labels must sit above their controls in consistent field blocks');
assert.ok(!fairUseMarkup.includes('<a-form-item'),
  'Fair Usage labels must not use inline form-item colon layout');
assert.ok(fairUseMarkup.includes("minWidth: '112px'"),
  'speed unit selectors must retain enough width to show the full unit');
const trusted = fs.readFileSync('web/html/component/trusted_devices.html', 'utf8');
const themeTokens = fs.readFileSync('web/assets/css/tokens.css', 'utf8');
assert.ok(trusted.includes("color: 'var(--text)'") && trusted.includes("color: 'var(--text-2)'") && trusted.includes("var(--border)"),
  'trusted-device details must use the shared semantic theme tokens');
assert.ok(/:root\s*\{[^}]*--text:\s*#1b2430;[^}]*--text-2:\s*#5a6675;/s.test(themeTokens),
  'light theme must define readable primary and secondary text tokens');
assert.ok(/body\.dark\s*\{[^}]*--text:\s*rgba\(255,255,255,\.88\);[^}]*--text-2:\s*rgba\(255,255,255,\.60\);/s.test(themeTokens),
  'dark theme must define high-contrast primary and secondary text tokens');
assert.ok(/html\[data-theme='ultra-dark'\] body\.dark\s*\{[^}]*--text:\s*rgba\(255,255,255,\.85\);[^}]*--text-2:\s*rgba\(255,255,255,\.58\);/s.test(themeTokens),
  'ultra-dark theme must define readable primary and secondary text tokens');
const trustedCss = fs.readFileSync('web/assets/css/custom.css', 'utf8');
assert.ok(trustedCss.includes('.dark .ant-calendar-date:active') &&
  /\.dark \.ant-calendar-date:active\s*\{[^}]*background-color:var\(--accent-strong\);[^}]*color:var\(--on-accent\)/s.test(trustedCss),
  'calendar pressed-date text must remain readable in dark themes');


// Semantic theme text colours must meet WCAG AA normal-text contrast (4.5:1).
// Include alpha-composited dark-theme tokens; treating rgba white as opaque
// would hide regressions in secondary and disabled-state text.
function themeBlock(selector) {
  const start = themeTokens.indexOf(selector);
  assert.ok(start >= 0, 'missing theme selector: ' + selector);
  const open = themeTokens.indexOf('{', start);
  const close = themeTokens.indexOf('}', open);
  assert.ok(open >= 0 && close > open, 'invalid theme block: ' + selector);
  return themeTokens.slice(open + 1, close);
}
function themeToken(block, name) {
  const match = block.match(new RegExp('(?:^|\\n)\\s*' + name + ':\\s*([^;]+);'));
  assert.ok(match, 'missing theme token: ' + name);
  return match[1].trim();
}
function parseThemeColor(value) {
  if (value.startsWith('#')) {
    let hex = value.slice(1);
    if (hex.length === 3) hex = [...hex].map(ch => ch + ch).join('');
    return [0, 2, 4].map(i => parseInt(hex.slice(i, i + 2), 16)).concat(1);
  }
  const match = value.match(/rgba?\(([^)]+)\)/);
  assert.ok(match, 'unsupported theme color: ' + value);
  const parts = match[1].split(',').map(Number);
  return [parts[0], parts[1], parts[2], parts.length > 3 ? parts[3] : 1];
}
function themeLuminance(color, background) {
  const fg = parseThemeColor(color), bg = parseThemeColor(background);
  const rgb = fg.slice(0, 3).map((channel, i) => channel * fg[3] + bg[i] * (1 - fg[3]));
  const linear = rgb.map(channel => {
    const value = channel / 255;
    return value <= 0.04045 ? value / 12.92 : Math.pow((value + 0.055) / 1.055, 2.4);
  });
  return 0.2126 * linear[0] + 0.7152 * linear[1] + 0.0722 * linear[2];
}
function themeContrast(foreground, background) {
  const a = themeLuminance(foreground, background);
  const b = themeLuminance(background, background);
  return (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
}
const lightTheme = themeBlock('2. Semantic colour - LIGHT');
const darkTheme = themeBlock('body.dark {');
const ultraTheme = themeBlock("html[data-theme='ultra-dark'] body.dark {");
for (const [name, block, surface] of [
  ['light', lightTheme, '#ffffff'],
  ['dark', darkTheme, '#151f31'],
  ['ultra-dark', ultraTheme, '#0c0e12'],
]) {
  for (const token of ['--text', '--text-2', '--text-3', '--accent', '--ok', '--info', '--warn', '--error', '--off']) {
    const ratio = themeContrast(themeToken(block, token), surface);
    assert.ok(ratio >= 4.5, name + ' ' + token + ' contrast is ' + ratio.toFixed(2) + ':1; expected at least 4.5:1');
  }
}
console.log('Light, dark and ultra-dark semantic text/status tokens meet WCAG AA contrast');
