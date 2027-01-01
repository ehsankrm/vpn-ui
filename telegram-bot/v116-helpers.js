/**
 * v1.1.6 sales-bot helpers:
 * - API Token authentication (bypasses password login limitation for 2FA-enabled accounts)
 * - GroupTier sync normalizer (gold/silver/bronze/eco)
 * - Protocol delivery metadata (.conf, .ovpn, .mobileconfig, native Android IKEv2 guide)
 * - Bilingual fa / en message helper
 * - Quick renewal request parser for subscription portal handoff
 */

export function buildPanelAuthHeaders(env = {}) {
  const token = String(env.PANEL_API_TOKEN || env.API_TOKEN || "").trim();
  if (token) {
    return { Authorization: `Bearer ${token}`, "X-API-Token": token };
  }
  return {};
}

export function normalizeGroupTiers(rawTiers = []) {
  if (!Array.isArray(rawTiers)) return [];
  return rawTiers
    .filter((t) => t && t.enabled !== false)
    .map((t) => ({
      id: Number(t.id || 0),
      name: String(t.name || ""),
      badgeKey: String(t.badgeKey || t.badge_key || "custom"),
      pricePerGiB: Number(t.pricePerGiB ?? t.price_per_gib ?? 0),
      currency: String(t.currency || "IRT"),
      maxDownloadKbps: Number(t.maxDownloadKbps ?? t.max_download_kbps ?? 0),
      maxUploadKbps: Number(t.maxUploadKbps ?? t.max_upload_kbps ?? 0),
      maxClients: Number(t.maxClients ?? t.max_clients ?? 0),
    }))
    .sort((a, b) => a.pricePerGiB - b.pricePerGiB);
}

export function buildNativeIkev2Guide(info = {}, lang = "fa") {
  const mode = String(info.mode || "mschapv2").toUpperCase();
  const server = String(info.server || "");
  const user = String(info.username || "");
  const pskId = String(info.pskId || "");
  if (lang === "en") {
    const lines = [
      `IKEv2 Native Setup (${mode})`,
      `Server: ${server}`,
      user ? `Username: ${user}` : null,
      pskId ? `IPSec Identifier: ${pskId}` : null,
      "1. Install CA certificate (.crt) if provided.",
      "2. Settings -> VPN -> Add VPN -> Type: IKEv2.",
      "3. Enter server and credentials above.",
    ];
    return lines.filter(Boolean).join("\n");
  }
  const lines = [
    `راهنمای اتصال بومی IKEv2 (${mode})`,
    `آدرس سرور: ${server}`,
    user ? `نام کاربری: ${user}` : null,
    pskId ? `شناسه IPSec: ${pskId}` : null,
    "۱. در صورت وجود، فایل گواهی CA (.crt) را نصب کنید.",
    "۲. تنظیمات → VPN → افزودن VPN → نوع: IKEv2.",
    "۳. مشخصات بالا را وارد کرده و متصل شوید.",
  ];
  return lines.filter(Boolean).join("\n");
}

export function protocolDeliveryFilename(protocol, accountName = "client") {
  const safe = String(accountName).replace(/[^a-zA-Z0-9._-]+/g, "_") || "client";
  switch (String(protocol || "").toLowerCase()) {
    case "wireguard":
    case "wg":
      return `${safe}-wireguard.conf`;
    case "amneziawg":
    case "awg":
      return `${safe}-amneziawg.conf`;
    case "openvpn":
    case "ovpn":
      return `${safe}.ovpn`;
    case "ikev2":
    case "mobileconfig":
      return `${safe}.mobileconfig`;
    default:
      return `${safe}.txt`;
  }
}

export const BILINGUAL_TEXT = {
  fa: {
    renewalReceived: "درخواست تمدید شما برای اشتراک زیر ثبت شد:",
    tiersTitle: "سطوح تعرفه فعال:",
    downloadHint: "فایل اتصال اختصاصی شما آماده است:",
  },
  en: {
    renewalReceived: "Your renewal request has been recorded for:",
    tiersTitle: "Active pricing tiers:",
    downloadHint: "Your dedicated connection file is ready:",
  },
};

export function tSales(lang, key) {
  const pack = BILINGUAL_TEXT[lang === "en" ? "en" : "fa"];
  return pack[key] || BILINGUAL_TEXT.en[key] || key;
}

export function parseQuickRenewalCommand(text = "") {
  const s = String(text || "").trim();
  const m = s.match(/^(?:\/start\s+)?renew[:_]([a-zA-Z0-9.@_-]+)$/i);
  if (!m) return null;
  return { account: m[1] };
}
