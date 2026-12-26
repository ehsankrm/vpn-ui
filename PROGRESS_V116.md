# VPN-UI v1.1.6 Progress Tracker

- **Base branch/commit:** `release/v1.1.4-final` @ `e899d7bdc63dff4c2c116a088b4d6b08b71f83b0`
- **Target branch:** `release/v1.1.6`
- **Version:** `config/version` = `1.1.6`
- **Draft PR:** `#72` (https://github.com/ehsankrm/vpn-ui/pull/72)

## Phase Status

| Phase | Scope | Status | Notes |
| --- | --- | --- | --- |
| Phase 1 | DB models (`GroupTier`, `OwnerWallet`, `WalletCreditBatch`, `WalletLedger`, `WalletTopupRequest`, `WalletAccountHold`, `ClientGroup.TierID`), AutoMigrate registration, strict RBAC (`requireWalletSuperAdmin()` HTTP 403) | VERIFIED | `TestWalletModelsAutoMigrateAndGroupTierRelation`, `TestRequireWalletSuperAdmin`, `TestWalletWriteRoutesEnforceStrict403ForNonOwner` |
| Phase 2 | Financial engine: Max-Tier Hold, instant Settle/Refund, `math/big` exact remainder carry, immutable snapshot, FIFO expiring batches, atomic `Auto-Renewal`, caps, top-up requests, CSV BOM + real transactional hooks wired into `web/service/groups.go` (`database/wallet_tx_hooks.go`) | VERIFIED | `go test -race -v ./database -run TestWallet` (6/6 PASS incl. `TestWalletEndToEndMultiTierHoldSettleRefundRelease`) |
| Phase 3 | Bento Wallet Dashboard (`web/html/wallet.html`), SVG badges, N:1 accordion, live preview, Super Admin controls, `/panel/wallet`, sidebar link, 13-locale i18n parity | VERIFIED | `TestTranslationKeyParity`, `TestAllLocaleMessagesRenderAndPreserveVariables`, Chrome screenshots captured (desktop `1280x900` + mobile `360x900` Persian RTL) |
| Phase 4 | IKEv2/IPSec RSA + optional `pskId` (sanitized via `sanitizeIkev2PskID` against injection) + legacy form parity (`web/html/form/protocol_legacy/ikev2.html`) + `eap-mschapv2` intact | VERIFIED | `TestLegacyInboundFormsCarryEveryField`, `TestIkev2RenderSwanctlRSAAndPSKID` |
| Phase 5 | Push fix commit to `release/v1.1.6` and monitor GitHub Actions CI (`Panel regression` + `Independent protocol regression`) | IN PROGRESS | Draft PR `#72` updated |

## Real Hardware / External Tests
- Ubuntu 24.04 live server runtime test: `NOT RUN`
- Android 12+ / iOS native IKEv2 device test: `NOT RUN`

## Finalization (2026-12-26)
- PR #73 merged into release/v1.1.6 (merge 9c20b24e). PR #72 intentionally NOT merged (its head is release/v1.1.6; base release/v1.1.4-final stays untouched).
- PR #71 (Xray-core v26.12.22) retargeted to release/v1.1.6, release synced in (b5971b0); Panel regression 51921290910 + 51921317701 and Quota Stage D-H 51921320267 (incl. patched-xray-core-e2e): SUCCESS; merged as 449de35.
- xl2tpd pinned to v1.3.21 (build/backend/build.sh).
- Sub-reseller form placeholders localized (13 locales, parity tests pass).
- SoftEther 5.2.5192: already latest, untouched.
- telemt: submodule at 1e6549df; upstream telemt has 3.5.17, but vpn-ui-telemt fork is not writable (403) -> BLOCKED, not updated.
- AmneziaWG: vendored awgsrc is a patched fork (PACKAGE_VERSION 1.0.0); upstream kernel module v3.1.20261113. Not updated (needs kernel-compat testing on Ubuntu 24.04) -> deferred.
- NOT RUN: Ubuntu 24.04 server tests; Android/iOS device tests (IKEv2 RSA/PSK, SoftEther); real Chromium run of /panel/wallet.

## Sub Portal, Telegram Bot & Sub-Reseller Parity (2026-12-26)
- Phase 1: PR #74 (third_party/telemt -> d7ce36de / 3.5.17) merged into release/v1.1.6 as de1cf0e.
- Phase 2 (sub/ + subpage.html): added sub/sub_portal_v116.go (white-label header, tags, safe last-seen without IP, estimated days left, speed/device summary, 7-day usage chart, smart link filtering ?tier/?online/?lowping, separate per-protocol cards, native phone IKEv2 MSCHAPv2/PSK/RSA tabs, troubleshooting 3-step guide, recent 10 renewals from WalletLedger, self-service Rotate Link & Telegram Alert endpoints) + unit tests sub/sub_portal_v116_test.go.
- Phase 3 (web/service/tgbot*): added web/service/tgbot_wallet_v116.go (low-balance/expiry/max-clients alerts, 3-button inline WalletTopupRequest approval strictly IsSuperAdmin, /wallet & /resellers with strict Owner Isolation & Sub-Reseller Parity, batch-activated & service-health alert formatters), wired into tgbot.go, and added negative RBAC tests in web/service/tgbot_wallet_v116_test.go.
- Phase 4 (telegram-bot/): replaced admin6501/vpn-ui links with ehsankrm/vpn-ui in README-SALES-BOT*.md; added telegram-bot/v116-helpers.js (API Token auth for 2FA accounts, GroupTier sync, protocol delivery filenames, bilingual fa/en native IKEv2 guide, quick-renewal parser) and telegram-bot/test/v116-helpers.test.js (4/4 pass).
- Phase 5: added [subscription.portal] keys to all 13 locale TOML files (parity tests PASS); go test -race ./sub and ./web/service targeted tests PASS; full ./sub, go vet, go build EXIT=0.
