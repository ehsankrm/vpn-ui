# VPN-UI v1.1.6 Progress Tracker

- **Base branch/commit:** `release/v1.1.4-final` @ `e899d7bdc63dff4c2c116a088b4d6b08b71f83b0`
- **Target branch:** `release/v1.1.6`
- **Version:** `config/version` = `1.1.6`
- **Draft PR:** pending final push (Phase 5)

## Phase Status

| Phase | Scope | Status | Notes |
| --- | --- | --- | --- |
| Phase 1 | DB models (`GroupTier`, `OwnerWallet`, `WalletCreditBatch`, `WalletLedger`, `WalletTopupRequest`, `WalletAccountHold`, `ClientGroup.TierID`), AutoMigrate registration, strict RBAC (`requireWalletSuperAdmin()` HTTP 403) | IMPLEMENTED | `database/model/wallet.go`, `database/model/group.go`, `database/db.go`, `web/controller/wallet_rbac.go`, unit tests |
| Phase 2 | Financial engine: Max-Tier Hold, instant Settle/Refund, `math/big` exact remainder carry (`1 GiB = 1073741824 B`), immutable price snapshot, group edit delta hold/release, FIFO expiring batches, atomic `Auto-Renewal` queued batches, caps (`max_clients`, daily/monthly spend), top-up request workflow, dashboard DTO, UTF-8 BOM CSV export | IMPLEMENTED | `database/wallet_service.go`, `database/wallet_admin_dashboard.go`, `database/wallet_service_test.go` |
| Phase 3 | Bento Wallet Dashboard (`web/html/wallet.html`), SVG gradient tier badges, accordion (`N:1`), live hold preview, usage breakdown, append-only ledger + CSV export, Super Admin controls, `/panel/wallet` route, sidebar link, 13-locale i18n parity | IMPLEMENTED | `web/html/wallet.html`, `web/controller/wallet.go`, `web/controller/xui.go`, `web/html/component/aSidebar.html`, all 13 `web/translation/translate.*.toml` |
| Phase 4 | IKEv2/IPSec RSA (`authMode = "rsa"`) + optional `pskId` for `psk` + `eap-mschapv2` preserved intact + unit test; Xray-core v26.12.22 repo access confirmed (`ehsankrm/vpn-ui-xray-core` PR #9 / `vpn-ui` PR #71 already green on Panel regression) | IMPLEMENTED | `web/service/ikev2.go`, `web/html/form/protocol/ikev2.html`, `web/service/ikev2_rsa_psk_test.go` |
| Phase 5 | Run full verification tests, commit & push `release/v1.1.6`, open Draft PR, verify GitHub Actions CI | IN PROGRESS | Next: wait for Go tests, commit & push, open Draft PR, watch CI |

## Real Hardware / External Tests
- Ubuntu 24.04 live server runtime test: `NOT RUN`
- Android 12+ / iOS native IKEv2 device test: `NOT RUN`
