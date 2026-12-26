import test from "node:test";
import assert from "node:assert/strict";
import {
  buildPanelAuthHeaders,
  normalizeGroupTiers,
  buildNativeIkev2Guide,
  protocolDeliveryFilename,
  tSales,
  parseQuickRenewalCommand,
} from "../v116-helpers.js";

test("buildPanelAuthHeaders uses API token for 2FA-enabled accounts", () => {
  const h = buildPanelAuthHeaders({ PANEL_API_TOKEN: "tok_abc123" });
  assert.equal(h.Authorization, "Bearer tok_abc123");
  assert.equal(h["X-API-Token"], "tok_abc123");
  assert.deepEqual(buildPanelAuthHeaders({}), {});
});

test("normalizeGroupTiers filters disabled tiers and sorts ascending by price", () => {
  const tiers = normalizeGroupTiers([
    { id: 1, name: "Gold", badge_key: "gold", price_per_gib: 20000, enabled: true },
    { id: 2, name: "Disabled", badge_key: "eco", price_per_gib: 1000, enabled: false },
    { id: 3, name: "Bronze", badge_key: "bronze", price_per_gib: 5000, enabled: true },
  ]);
  assert.equal(tiers.length, 2);
  assert.equal(tiers[0].badgeKey, "bronze");
  assert.equal(tiers[1].badgeKey, "gold");
});

test("protocolDeliveryFilename and native IKEv2 bilingual guide", () => {
  assert.equal(protocolDeliveryFilename("wireguard", "ali@v1"), "ali_v1-wireguard.conf");
  assert.equal(protocolDeliveryFilename("awg", "ali"), "ali-amneziawg.conf");
  assert.equal(protocolDeliveryFilename("openvpn", "ali"), "ali.ovpn");
  assert.equal(protocolDeliveryFilename("ikev2", "ali"), "ali.mobileconfig");
  assert.match(buildNativeIkev2Guide({ mode: "rsa", server: "vpn.ex.com" }, "fa"), /RSA/);
  assert.match(buildNativeIkev2Guide({ mode: "psk", server: "vpn.ex.com", pskId: "id1" }, "en"), /IPSec Identifier: id1/);
  assert.equal(tSales("fa", "tiersTitle"), "سطوح تعرفه فعال:");
  assert.equal(tSales("en", "tiersTitle"), "Active pricing tiers:");
});

test("parseQuickRenewalCommand extracts account identifier", () => {
  assert.deepEqual(parseQuickRenewalCommand("/start renew:vip@ex.com"), { account: "vip@ex.com" });
  assert.deepEqual(parseQuickRenewalCommand("renew_user1"), { account: "user1" });
  assert.equal(parseQuickRenewalCommand("/help"), null);
});
