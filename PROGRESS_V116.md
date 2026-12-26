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
