# اجرای کنترل‌شده مهاجرت Stage G در Staging

این ابزار فقط برای مهاجرت legacy reseller data به Quota در یک دیتابیس **آزمایشی** است.
Runner دیتابیس را از تنظیمات پنل پیدا نمی‌کند، هیچ schema migration یا AutoMigrate اجرا نمی‌کند،
و فقط فایل صریح داده‌شده با `--db` را باز می‌کند.

## پیش‌نیازهای اجباری

- یک کپی staging از دیتابیس واقعی، روی میزبان/محیط جدا از Production.
- توقف کامل سرویس vpn-ui که دیتابیس staging را باز نگه می‌دارد.
- تهیه و بررسی یک backup سازگار SQLite شامل آخرین وضعیت WAL.
- ثبت مسیر مطلق دیتابیس و backup؛ نام مسیر دیتابیس باید شامل `staging` باشد؛ از symlink یا hard-link برای backup استفاده نکنید.
- ابتدا DryRun و بررسی انسانی کامل گزارش، مخصوصاً `skipped`ها و تعداد quota/lot/allocationها.
- جدول‌های `client_groups` و `group_inbounds` باید وجود داشته باشند؛ هر Inbound مورد استفاده باید دقیقاً به یک Group معتبر متصل باشد. نگاشت ناقص یا چندگانه باعث توقف/رد مهاجرت می‌شود.
- Stage G شناسهٔ Group را از `group_inbounds` استخراج می‌کند؛ هرگز Inbound ID را به‌عنوان Group ID در quota یا allocation ذخیره نمی‌کند.
- اثرانگشت DryRun علاوه بر داده‌های قدیمی، نگاشت‌های `client_groups` و `group_inbounds` و وضعیت فعلی جداول quota را نیز پوشش می‌دهد؛ هر تغییر بین DryRun و Apply، هش تأییدشده را نامعتبر می‌کند.
- Apply فقط با همان Operation Key و Plan SHA-256 که از DryRun بررسی‌شده گرفته شده است.

نمونه متغیرها (مسیرها را با مسیر واقعی staging جایگزین کنید):

```bash
DB=/srv/vpn-ui-staging/vpn-ui.db
BACKUP=/srv/vpn-ui-staging/backups/vpn-ui-before-stage-g.db
KEY=stage-g-staging-2026-12-21
```

## 1) Backup و بررسی

با توقف سرویس staging، یک backup SQLite تهیه کنید. نمونه با sqlite3:

```bash
sqlite3 "$DB" ".backup '$BACKUP'"
test -s "$BACKUP"
sqlite3 "$BACKUP" "PRAGMA integrity_check;"
```

خروجی بررسی integrity باید دقیقاً `ok` باشد. Backup را در مسیر جدا از دیتابیس نگه دارید.
این Runner وجود backup غیرخالی را بررسی می‌کند، اما صحت/تازگی backup را به‌جای اپراتور تضمین نمی‌کند.

## 2) DryRun (فقط خواندنی)

از ریشه مخزن اجرا کنید:

```bash
go run ./cmd/stageg-migrate \
  --mode dry-run \
  --environment staging \
  --db "$DB" \
  --operation-key "$KEY" \
  --actor-user-id 1
```

Runner دیتابیس را با SQLite `mode=ro` باز می‌کند و JSON شامل شمارنده‌ها، موارد ردشده و
`planSha256` چاپ می‌کند. خروجی را ذخیره و بازبینی کنید. وجود حتی یک مورد مبهم یا skipped
نیازمند بررسی و تصمیم اپراتور است؛ ابزار عمداً داده نامطمئن را حدس نمی‌زند.

## 3) Apply با تأیید دو مرحله‌ای

فقط پس از تأیید گزارش DryRun و backup:

```bash
go run ./cmd/stageg-migrate \
  --mode apply \
  --environment staging \
  --db "$DB" \
  --confirm-db-path "$DB" \
  --backup "$BACKUP" \
  --confirm I_CONFIRMED_STAGING_MAINTENANCE_AND_BACKUP \
  --operation-key "$KEY" \
  --actor-user-id 1 \
  --plan-sha256 '<SHA256_FROM_DRY_RUN>'
```

Runner ابتدا همان DryRun را دوباره از اتصال read-only محاسبه می‌کند. اگر hash عوض شده باشد،
Apply را رد می‌کند. سپس با اتصال SQLite `mode=rw` تابع مهاجرت موجود را اجرا می‌کند.
Operation Key در دیتابیس ثبت می‌شود و اجرای مجدد همان کلید idempotent است.

**اگر دیتابیس بین DryRun و Apply تغییر کند، عملیات را متوقف کنید، DryRun جدید بگیرید و دوباره
بازبینی کنید.** سرویس staging باید در تمام این مراحل متوقف بماند.

## 4) کنترل نتیجه و Rollback

پس از Apply، JSON خروجی را با DryRun مقایسه کنید و quotaها، lotها، allocationها، source slices
و ledger را در دیتابیس staging بازبینی کنید. قبل از هر مصرف آزمایشی، اگر rollback لازم شد:

```bash
go run ./cmd/stageg-migrate \
  --mode rollback \
  --environment staging \
  --db "$DB" \
  --confirm-db-path "$DB" \
  --backup "$BACKUP" \
  --confirm I_CONFIRMED_STAGING_MAINTENANCE_AND_BACKUP \
  --operation-key "$KEY" \
  --actor-user-id 1
```

Rollback عمداً رد می‌شود اگر ledger entry خارج از عملیات مهاجرت روی quotaهای ساخته‌شده وجود داشته
باشد؛ بنابراین بعد از ایجاد مصرف/تغییرات جدید، انتظار rollback خودکار نداشته باشید. جدول‌های legacy
حذف یا بازنویسی نمی‌شوند. Rollback تکراری برای همان عملیات بی‌خطر است.

## محدودیت‌ها و ممنوعیت‌ها

- این Runner مجوز اجرای Production نیست؛ `--environment production` را نمی‌پذیرد.
- مسیر DB باید absolute، فایل regular موجود و بدون symlink باشد.
- schema باید از قبل کامل باشد؛ Runner هیچ table یا migrationی ایجاد نمی‌کند.
- برای Apply/Rollback وجود backup غیرخالی، تکرار دقیق مسیر DB و عبارت تأیید اجباری است.
- این ابزار backup را تولید نمی‌کند و صحت آن را تضمین نمی‌کند.
- ابتدا فقط روی staging clone اجرا کنید. موفقیت staging به‌تنهایی مجوز Release نیست.
