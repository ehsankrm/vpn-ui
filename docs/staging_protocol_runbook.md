# ماتریس و Runbook تست عملی Staging — VPN-UI v1.1.4 (ردیف‌های E-15 تا E-23)

> **وضعیت واقعی:** این تست‌ها به‌دلیل نبود کرنل کامل/دستگاه واقعی در محیط CI هنوز **اجرا نشده‌اند (`NOT RUN`)** و نباید با تست‌های Mock، Fixture یا CI جایگزین شوند.
> **محدودیت ایمنی:** هیچ دستوری از این سند نباید روی سرور Production اجرا شود. تمام اسکریپت‌های تغییردهنده دارای کنترل قطعی محیط Staging هستند.

---

## ۲.۱. مشخصات محیط Staging و گارد جلوگیری از اجرای تصادفی روی Production

| مورد | مشخصات / مقدار ثبت‌شده در زمان اجرا |
|---|---|
| سیستم‌عامل پشتیبانی‌شده | Ubuntu 24.04 LTS (پیشنهادی) |
| نسخه Kernel | ثبت با `uname -r` |
| معماری CPU | `amd64` یا `arm64` (ثبت با `uname -m`) |
| منابع پیشنهادی | حداقل 2 vCPU، 4 GiB RAM، 20 GiB فضای آزاد دیسک |
| سطح دسترسی | `root` یا `sudo` بدون محدودیت netns/nftables/systemd |
| نسخه باینری VPN-UI | `1.1.4` (تأیید با `<bin> -v`) |
| مسیر دیتابیس Staging | الزامی: حاوی رشته `staging` (مثال: `/var/lib/vpn-ui-staging/x-ui.db`) |
| مسیر Backup Staging | `/var/backups/vpn-ui-staging/` (خارج از مسیر DB فعال، بدون symlink/hard-link) |
| مسیر تنظیمات جانبی | `/etc/vpn-ui-staging/` و واحدهای systemd مربوطه |
| شناسه قطعی محیط | فایل `/etc/vpn-ui-staging.env` با مقدار `VPNUI_ENV=staging` |

### گارد اجباری در ابتدای تمام اسکریپت‌های تغییردهنده
```bash
set -euo pipefail

require_staging_env() {
  local db_path="${1:?DB path is required}"
  if [[ "${VPNUI_ENV:-}" != "staging" ]]; then
    echo "ABORT: VPNUI_ENV must be exactly 'staging' (got '${VPNUI_ENV:-unset}')." >&2
    exit 1
  fi
  if [[ ! -f /etc/vpn-ui-staging.marker ]]; then
    echo "ABORT: Missing /etc/vpn-ui-staging.marker; refusing to touch non-staging host." >&2
    exit 1
  fi
  if [[ "$db_path" != *staging* ]]; then
    echo "ABORT: DB path '$db_path' must contain 'staging'." >&2
    exit 1
  fi
  if [[ -L "$db_path" ]]; then
    echo "ABORT: DB path '$db_path' is a symlink." >&2
    exit 1
  fi
}
```

---

## ۲.۲. بررسی پیش‌نیازهای Kernel و شبکه

> صرف وجود نام یک ماژول یا باینری اثبات آمادگی پروتکل نیست. باید تفاوت «نبود قابلیت کرنل» و «خطای دسترسی/permission» به‌درستی تفکیک شود.

```bash
set -u

check_cap() {
  local label="$1"
  shift
  if out="$("$@" 2>&1)"; then
    echo "[OK] $label"
  else
    local rc=$?
    if echo "$out" | grep -qiE "permission denied|operation not permitted"; then
      echo "[PERM_ERROR rc=$rc] $label :: $out"
    else
      echo "[UNSUPPORTED rc=$rc] $label :: $out"
    fi
  fi
}

echo "os=$(. /etc/os-release 2>/dev/null && echo "${PRETTY_NAME:-unknown}")"
echo "kernel=$(uname -r) arch=$(uname -m)"
check_cap "netns" bash -c 'sudo ip netns add rr_probe_ns && sudo ip netns del rr_probe_ns'
check_cap "nftables" sudo nft list tables
check_cap "tun_device" test -c /dev/net/tun
check_cap "ip_forwarding" bash -c 'test "$(sysctl -n net.ipv4.ip_forward)" -ge 0'
check_cap "xfrm_user" bash -c 'sudo modprobe xfrm_user 2>/dev/null || true; sudo ip xfrm state'
check_cap "wireguard" bash -c 'sudo modprobe wireguard 2>/dev/null || true; sudo ip link add wg_probe_ci type wireguard && sudo ip link del wg_probe_ci'
check_cap "ppp_device" bash -c 'sudo modprobe ppp_generic 2>/dev/null || true; test -c /dev/ppp'
check_cap "iproute2" command -v ip
```

| بررسی | پیش‌نیاز | خروجی مورد انتظار | Exit Code | Cleanup | تفسیر شکست |
|---|---|---|---|---|---|
| `netns` | `sudo` + `iproute2` | `[OK] netns` | `0` | `ip netns del rr_probe_ns` | `PERM_ERROR`: مجوز `CAP_SYS_ADMIN` نیست؛ `UNSUPPORTED`: کرنل فاقد netns |
| `nftables` | `nft` + `CAP_NET_ADMIN` | `[OK] nftables` | `0` | فقط خواندنی | عدم پشتیبانی `nf_tables` یا کمبود دسترسی |
| `/dev/net/tun` | درایور `tun` | `[OK] tun_device` | `0` | فقط خواندنی | لود نشدن ماژول `tun` یا محدودیت کانتینر |
| `xfrm_user` | `modprobe xfrm_user` | `[OK] xfrm_user` | `0` | فقط خواندنی | `Protocol not supported` یعنی IKEv2 روی این کرنل غیرممکن است |
| `wireguard` | `modprobe wireguard` | `[OK] wireguard` | `0` | `ip link del wg_probe_ci` | `Unknown device type` یعنی نبود ماژول کرنل |
| `/dev/ppp` | `modprobe ppp_generic` | `[OK] ppp_device` | `0` | فقط خواندنی | نبود PPP برای L2TP/PPTP |

---

## ۲.۳. نصب و وابستگی‌های هر پروتکل

| پروتکل | باینری‌های لازم | نسخه / Pin | سرویس‌ها / پورت‌ها | وابستگی کرنل | تشخیص نصب ناقص | توقف و حذف ایمن |
|---|---|---|---|---|---|---|
| IKEv2/IPsec | `swanctl`, `strongswan`, `charon-systemd` | نسخه پکیج distro + ثبت `swanctl --version` | `strongswan` / UDP `500`, `4500` | `xfrm_user`, `esp4`/`esp6` | نبود `swanctl --stats` یا خطای XFRM | توقف سرویس، حذف config/SA و بررسی `ip xfrm state` |
| L2TP/IPsec | `xl2tpd`, `pppd`, `swanctl` | ثبت نسخه هر باینری | `xl2tpd`, `strongswan` / UDP `1701`, `500`, `4500` | `ppp_generic`, `/dev/ppp`, `xfrm_user` | نبود `/dev/ppp` یا شکست bind | توقف سرویس، حذف اینترفیس `ppp*` و قواعد nftables |
| PPTP *(ناامن)* | `pptpd`, `pppd` | ثبت نسخه پکیج | `pptpd` / TCP `1723`, GRE `47` | `ppp_generic`, `nf_conntrack_pptp` | شکست GRE/MPPE | توقف و حذف کامل (**هشدار:** PPTP به‌دلیل ضعف‌های رمزنگاری گزینه امن نیست) |
| OpenConnect | `ocserv`, `occtl` | ثبت `ocserv --version` | `ocserv` / TCP+UDP `443` (یا پورت تنظیم‌شده) | `/dev/net/tun` | شکست `occtl show status` | توقف سرویس، پاک‌سازی `vpns*` و قواعد nftables |
| SSTP | `sstpd` یا `accel-ppp` | ثبت نسخه | سرویس SSTP / TCP `443` (یا اختصاصی) | `ppp_generic`, `/dev/ppp` | خطای TLS/PPP | توقف سرویس، پاک‌سازی نشست‌ها و قواعد |
| AmneziaWG | `awg`, `awg-quick` | نسخه pinned build/package | interface `awg*` / UDP | ماژول یا userspace AmneziaWG + `/dev/net/tun` | نبود handshake یا خطای `awg show` | `awg-quick down` و بررسی نبود interface یتیم |
| MTProto | `telemt` | نسخه pinned | سرویس `telemt` / TCP اختصاصی | شبکه عادی | صرفاً alive بودن process کافی نیست؛ handshake کلاینت لازم است | توقف سرویس و پاک‌سازی قواعد/فایل‌ها |
| SoftEther | باینری buildشده از سورس `5.2.5192` | `5.2.5192` + SHA-256 pin | `vpnserver` + `vpncmd` / پورت‌های hub | `tun`/SecureNAT + shared libs (`amd64`/`arm64`) | خطای `ldd` یا عدم پاسخ `vpncmd` | توقف `vpnserver`، حذف hub/user آزمایشی و بررسی `ps`/`ss` |

---

## ۲.۴. Backup و Restore ایمن SQLite (جایگزین کپی مستقیم فایل WAL)

> کپی ساده فایل `.db` هنگام فعال بودن `WAL` تضمین سازگاری تراکنشی ندارد. همیشه از **SQLite Online Backup API** یا دستور `sqlite3 ".backup"` استفاده شود.

```bash
set -euo pipefail

DB_PATH="${STAGING_DB_PATH:?Set STAGING_DB_PATH}"
BACKUP_DIR="${STAGING_BACKUP_DIR:?Set STAGING_BACKUP_DIR}"
TS="$(date -u +%Y%m%dT%H%M%SZ)"
BACKUP_FILE="$BACKUP_DIR/vpn-ui-staging-$TS.db"

# گارد محیط
[[ "${VPNUI_ENV:-}" == "staging" && -f /etc/vpn-ui-staging.marker && "$DB_PATH" == *staging* && ! -L "$DB_PATH" ]] || {
  echo "ABORT: Not a verified staging environment." >&2
  exit 1
}

mkdir -p "$BACKUP_DIR"
ls -la "${DB_PATH}" "${DB_PATH}-wal" "${DB_PATH}-shm" 2>/dev/null || true

# Online backup سازگار با WAL
sqlite3 "$DB_PATH" ".timeout 10000" ".backup '$BACKUP_FILE'"

# راستی‌آزمایی سلامت و FK
sqlite3 "$BACKUP_FILE" "PRAGMA integrity_check;" | tee "$BACKUP_FILE.integrity.txt"
sqlite3 "$BACKUP_FILE" "PRAGMA foreign_key_check;" | tee "$BACKUP_FILE.fk.txt"
sha256sum "$BACKUP_FILE" | tee "$BACKUP_FILE.sha256"

# ذخیره جداگانه تنظیمات جانبی
tar -czf "$BACKUP_FILE.configs.tar.gz" -C /etc vpn-ui-staging 2>/dev/null || true
```

### دستورالعمل Restore آزمایشی (فقط روی DB موقت Staging)
1. توقف سرویس Staging: `sudo systemctl stop vpn-ui-staging`.
2. تطبیق SHA-256 فایل Backup: `sha256sum -c "$BACKUP_FILE.sha256"`.
3. بررسی دقیق مسیر مقصد (حاوی `staging` و غیر از DB اصلی Production).
4. پاک‌سازی فایل‌های قدیمی `${TARGET_DB}-wal` و `${TARGET_DB}-shm` **فقط پس از توقف کامل سرویس** و جایگزینی از فایل Backup تأییدشده.
5. اجرای `PRAGMA integrity_check;` و `PRAGMA foreign_key_check;` روی مقصد و سپس راه‌اندازی سرویس.

---

## ۲.۵. ماتریس کامل تست پروتکل‌ها و قواعد سنجش مصرف

برای **هر پروتکل** تمام ۱۹ گام زیر باید با شواهد ثبت شوند:
1. نصب تمیز، 2. راه‌اندازی، 3. تولید و دریافت تنظیمات Client، 4. اتصال واقعی Client، 5. Upload، 6. Download، 7. ترافیک دوطرفه، 8. قطع اتصال، 9. اتصال مجدد، 10. Restart سرویس، 11. Restart سرور Staging، 12. اعمال Quota، 13. ثبت مصرف در Ledger، 14. جلوگیری از دوباره‌شماری، 15. توقف Client، 16. بازیابی پس از Restart، 17. حذف Client، 18. حذف پروتکل، 19. Rollback کامل.

### معیارهای پذیرش مشترک
- مصرف شبکه واقعی (tx/rx سمت کلاینت/سرور) با delta ثبت‌شده در `client_traffics` / `quota_allocations` / `quota_ledger_entries` تطابق داشته باشد.
- پس از Restart سرویس/سرور هیچ مصرفی دوباره کسر نشود (idempotency).
- کسر Quota همیشه از `GroupID` کاننیکال انجام شود و **هرگز** `InboundID` جایگزین `GroupID` نشود.
- در Client چندگروهی، مصرف به Group صحیح نسبت داده شود و دوباره‌شماری رخ ندهد.
- پس از Delete هیچ rule در `nftables`، interface، route یا process یتیم باقی نماند.

---

## ۲.۶. ماتریس جداگانه IKEv2/IPsec برای Android Native و iOS Native

| فیلد ثبتی | Android Native | iOS Native |
|---|---|---|
| مدل دستگاه | `[ ]` | `[ ]` |
| نسخه سیستم‌عامل | `[ ]` | `[ ]` |
| روش وارد کردن Profile | `[ ]` | `[ ]` |
| موفقیت اتصال | `NOT RUN` | `NOT RUN` |
| IP اختصاص‌یافته | `[ ]` | `[ ]` |
| DNS | `[ ]` | `[ ]` |
| Upload / Download واقعی | `NOT RUN` | `NOT RUN` |
| قطع و وصل مجدد | `NOT RUN` | `NOT RUN` |
| جابه‌جایی Wi-Fi ↔ Mobile Data | `NOT RUN` | `NOT RUN` |
| Sleep / Wake دستگاه | `NOT RUN` | `NOT RUN` |
| اعمال Quota | `NOT RUN` | `NOT RUN` |
| ثبت Ledger | `NOT RUN` | `NOT RUN` |
| رفتار پس از Restart سرور | `NOT RUN` | `NOT RUN` |
| زمان اجرا / شواهد / خطا | `[ ]` | `[ ]` |

---

## ۲.۷. تست L2TP و PPTP
- وابستگی‌های PPP، ایجاد Tunnel، احراز هویت، تخصیص IP، ترافیک دوطرفه، مصرف، قطع/وصل، Restart و Cleanup باید جداگانه بررسی شوند.
- **هشدار امنیتی PPTP:** به دلیل ضعف‌های شناخته‌شده رمزنگاری (MS-CHAPv2/MPPE)، PPTP نباید به‌عنوان گزینه امن به کاربران نهایی توصیه شود.

## ۲.۸. تست OpenConnect و SSTP
- برای هرکدام به‌صورت مستقل: نصب/پیکربندی، احراز هویت، اتصال، تخصیص IP، ترافیک واقعی، مصرف، Quota، قطع/وصل، Recovery، حذف و Rollback.

## ۲.۹. تست AmneziaWG و MTProto
- **AmneziaWG:** سازگاری کرنل/userspace، ایجاد interface، handshake واقعی، ترافیک دوطرفه، قطع/وصل، Quota/Ledger، Restart و Recovery.
- **MTProto (`telemt`):** بررسی نسخه `telemt`، راه‌اندازی سرویس، **اتصال واقعی کلاینت Telegram** (نه صرفاً زنده بودن process)، ترافیک دوطرفه، مصرف/Ledger، قطع/وصل، Restart/Recovery و حذف/Cleanup.

## ۲.۱۰. تست SoftEther `5.2.5192` (`amd64` و `arm64` جداگانه)
- Build و SHA-256 pin، بررسی shared libraries با `ldd`، راه‌اندازی سرویس، ایجاد Hub و User، اتصال Client واقعی، ترافیک دوطرفه، مصرف/Quota/Ledger، قطع/وصل، Restart و Rollback — با جدول نتیجه جداگانه برای `amd64` و `arm64`.

---

## ۲.۱۱. چرخه Update و حفظ اتصال کاربران
1. ثبت کاربران و نشست‌های فعال و شمارنده‌های فعلی مصرف.
2. ثبت نسخه باینری و فایل‌های تنظیمات فعلی.
3. اجرای Backup آنلاین سازگار با WAL (بخش ۲.۴).
4. نصب نسخه جدید در Staging.
5. بررسی پایداری Tunnelهای فعال و افت ترافیک.
6. تطبیق مصرف و Ledger (عدم دوباره‌شماری).
7. بررسی وضعیت سرویس‌ها، `nftables` و Routeها.
8. Restart کنترل‌شده و بررسی اتصال مجدد.
9. تصمیم Go/No-Go بر اساس آستانه‌های مصوب کاربر (*آستانه عددی قطعی بدون تأیید کاربر فرض نمی‌شود*).
10. اجرای Rollback کامل در صورت شکست هر مرحله.

## ۲.۱۲. Rollback کامل (فراتر از بازگردانی DB)
موارد الزامی در Rollback:
1. باینری قبلی
2. دیتابیس (`sqlite3 .backup` تأییدشده با SHA-256)
3. پاک‌سازی/بازنشانی کنترل‌شده `WAL` و `SHM` پس از توقف سرویس
4. تنظیمات `/etc/vpn-ui-staging/` و فایل‌های جانبی
5. واحدهای systemd و راه‌اندازی مجدد
6. Interfaceهای تونل و Routeهای اضافی
7. قواعد `nftables`
8. منابع پروتکلی و نشست‌های Client
9. تطبیق مجدد سلامت DB (`integrity_check` + `foreign_key_check`) و Ledger
10. تأیید نبود منابع یا پروسه‌های یتیم

---

## ۳. جدول گزارش نتایج نهایی (فقط وضعیت‌های مجاز)

> وضعیت‌های مجاز: `NOT RUN` | `BLOCKED` | `PASS` | `FAIL` | `NEEDS INVESTIGATION`

| Protocol | Environment | OS/Kernel | Client | Install | Real Connection | Upload/Download | Quota | Ledger | Restart | Recovery | Rollback | Evidence | Result |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| IKEv2/IPsec | Staging | TBD | Android Native | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | نیازمند دستگاه و کرنل XFRM | BLOCKED |
| IKEv2/IPsec | Staging | TBD | iOS Native | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | نیازمند دستگاه و کرنل XFRM | BLOCKED |
| L2TP/IPsec | Staging | TBD | Native Client | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | نیازمند `/dev/ppp` و XFRM | BLOCKED |
| PPTP *(ناامن)* | Staging | TBD | Native Client | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | نیازمند `/dev/ppp` و GRE | BLOCKED |
| OpenConnect | Staging | TBD | Official Client | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | نیازمند Staging واقعی | BLOCKED |
| SSTP | Staging | TBD | Official Client | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | نیازمند Staging واقعی | BLOCKED |
| AmneziaWG | Staging | TBD | Official Client | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | نیازمند ماژول/کلاینت واقعی | BLOCKED |
| MTProto (`telemt`) | Staging | TBD | Telegram Real | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | نیازمند Staging و کلاینت واقعی | BLOCKED |
| SoftEther `5.2.5192` (`amd64`) | Staging | TBD | Official Client | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | CI build pass؛ اتصال واقعی اجرا نشده | BLOCKED |
| SoftEther `5.2.5192` (`arm64`) | Staging | TBD | Official Client | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | NOT RUN | CI build pass؛ اتصال واقعی اجرا نشده | BLOCKED |
