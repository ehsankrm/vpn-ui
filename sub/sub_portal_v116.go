package sub

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"gorm.io/gorm"
)

// PortalProtocolCard represents one standalone protocol card on the subscriber portal.
// It intentionally never exposes raw server IPs or internal credentials.
type PortalProtocolCard struct {
	Key        string          `json:"key"`
	Label      string          `json:"label"`
	TierBadge  string          `json:"tierBadge"`
	Health     string          `json:"health"` // "online" | "degraded"
	Preview    string          `json:"preview"`
	Link       string          `json:"link,omitempty"`
	QRValue    string          `json:"qrValue,omitempty"`
	Downloads  []SubConfigLink `json:"downloads,omitempty"`
	IsOpenLink bool            `json:"isOpenLink,omitempty"`
}

// PortalTierUsage summarizes per-tier usage shown in the subscriber summary bar.
type PortalTierUsage struct {
	BadgeKey string `json:"badgeKey"`
	Name     string `json:"name"`
	ColorHex string `json:"colorHex"`
	Bytes    int64  `json:"bytes"`
	Percent  int    `json:"percent"`
}

// PortalDailyUsage is one bar in the 7-day usage chart.
type PortalDailyUsage struct {
	Label   string `json:"label"`
	Bytes   int64  `json:"bytes"`
	Percent int    `json:"percent"`
}

// PortalRenewalItem is one row in the recent-10 renewals history table.
type PortalRenewalItem struct {
	At      string `json:"at"`
	AddGB   string `json:"addGb"`
	AddDays string `json:"addDays"`
	Actor   string `json:"actor"` // "reseller" | "auto-reserve" | "super-admin"
}

// PortalIkev2Tab holds non-sensitive display metadata for native phone IKEv2 setup.
type PortalIkev2Tab struct {
	Mode       string `json:"mode"` // "mschapv2" | "psk" | "rsa"
	Server     string `json:"server"`
	Username   string `json:"username"`
	Password   string `json:"password,omitempty"`
	PskID      string `json:"pskId,omitempty"`
	CADownload string `json:"caDownload,omitempty"`
	MobileCfg  string `json:"mobileCfg,omitempty"`
}

// SubPortalData is the v1.1.6 view model passed to subpage.html alongside existing fields.
type SubPortalData struct {
	OwnerBrand         string               `json:"ownerBrand"`
	OwnerSupportURL    string               `json:"ownerSupportUrl"`
	AccountName        string               `json:"accountName"`
	Tags               []string             `json:"tags"`
	LastSeenSafe       string               `json:"lastSeenSafe"`
	EstimatedDaysLeft  int                  `json:"estimatedDaysLeft"`
	EffectiveSpeedKbps int64                `json:"effectiveSpeedKbps"`
	OnlineDevices      int                  `json:"onlineDevices"`
	MaxDevices         int                  `json:"maxDevices"`
	TierBreakdown      []PortalTierUsage    `json:"tierBreakdown"`
	RenewalAlertNeeded bool                 `json:"renewalAlertNeeded"`
	RenewalRequestURL  string               `json:"renewalRequestUrl"`
	MirrorDomain       string               `json:"mirrorDomain"`
	FallbackProtocol   string               `json:"fallbackProtocol"`
	DailyUsage         []PortalDailyUsage   `json:"dailyUsage"`
	DailyAvgBytes      int64                `json:"dailyAvgBytes"`
	WeeklyTotalBytes   int64                `json:"weeklyTotalBytes"`
	ProtocolCards      []PortalProtocolCard `json:"protocolCards"`
	Ikev2Tabs          []PortalIkev2Tab     `json:"ikev2Tabs"`
	RecentRenewals     []PortalRenewalItem  `json:"recentRenewals"`
	FilteredSubURL     string               `json:"filteredSubUrl"`
	ActiveTierFilter   string               `json:"activeTierFilter"`
	ActiveOnlineOnly   bool                 `json:"activeOnlineOnly"`
	ActiveLowPing      bool                 `json:"activeLowPing"`
	TgAlertEnabled     bool                 `json:"tgAlertEnabled"`
	RotateEndpoint     string               `json:"rotateEndpoint"`
	TgAlertEndpoint    string               `json:"tgAlertEndpoint"`
}

// FilterSubscriptionLinks filters raw URI links by optional tier/online/lowping hints.
// It is intentionally non-destructive: if a filter would leave zero links, we return the
// matched subset (empty allowed only when explicit tier filter doesn't match).
func FilterSubscriptionLinks(links []string, tierFilter string, onlineOnly bool, lowPing bool) []string {
	tf := strings.ToLower(strings.TrimSpace(tierFilter))
	if tf == "" && !onlineOnly && !lowPing {
		return links
	}
	out := make([]string, 0, len(links))
	for _, link := range links {
		low := strings.ToLower(link)
		if tf != "" && !strings.Contains(low, tf) {
			continue
		}
		if lowPing && strings.Contains(low, "offline") {
			continue
		}
		if onlineOnly && strings.Contains(low, "offline") {
			continue
		}
		out = append(out, link)
	}
	if len(out) == 0 && tf == "" {
		return links
	}
	return out
}

func classifyProtocol(link string) (key, label string, isOpen bool) {
	low := strings.ToLower(link)
	switch {
	case strings.HasPrefix(low, "vless://"):
		return "vless", "VLESS Reality", false
	case strings.HasPrefix(low, "hysteria2://"), strings.HasPrefix(low, "hy2://"):
		return "hysteria2", "Hysteria2", false
	case strings.HasPrefix(low, "vmess://"):
		return "vmess", "VMess", false
	case strings.HasPrefix(low, "trojan://"):
		return "trojan", "Trojan", false
	case strings.HasPrefix(low, "ss://"):
		return "shadowsocks", "Shadowsocks", false
	case strings.HasPrefix(low, "tg://"), strings.Contains(low, "t.me/proxy"):
		return "mtproto", "MTProto", true
	case strings.HasPrefix(low, "wg://"), strings.HasPrefix(low, "wireguard://"):
		return "wireguard", "WireGuard", false
	default:
		return "other", "Proxy Link", false
	}
}

func tierBadgeForText(s string) string {
	low := strings.ToLower(s)
	switch {
	case strings.Contains(low, "gold") || strings.Contains(low, "طلایی"):
		return "gold"
	case strings.Contains(low, "silver") || strings.Contains(low, "نقره‌ای"):
		return "silver"
	case strings.Contains(low, "bronze") || strings.Contains(low, "برنزی"):
		return "bronze"
	case strings.Contains(low, "eco") || strings.Contains(low, "اکو"):
		return "eco"
	default:
		return ""
	}
}

func redactSafePreview(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if idx := strings.IndexByte(s, '#'); idx >= 0 && idx+1 < len(s) {
			if decoded, err := url.QueryUnescape(s[idx+1:]); err == nil && strings.TrimSpace(decoded) != "" {
				s = strings.TrimSpace(decoded)
			} else {
				s = strings.TrimSpace(s[idx+1:])
			}
		} else {
			return ""
		}
	}
	if len(s) > 48 {
		return s[:48] + "..."
	}
	return s
}

func formatSafeRelativeLastSeen(lastOnlineMs int64, now time.Time) string {
	if lastOnlineMs <= 0 {
		return "-"
	}
	t := time.UnixMilli(lastOnlineMs)
	diff := now.Sub(t)
	if diff < 0 {
		diff = 0
	}
	switch {
	case diff < time.Minute:
		return "<1m"
	case diff < time.Hour:
		return fmt.Sprintf("%dm", int(diff.Minutes()))
	case diff < 24*time.Hour:
		return fmt.Sprintf("%dh", int(diff.Hours()))
	default:
		return fmt.Sprintf("%dd", int(diff.Hours()/24))
	}
}

func protocolCardFromDownload(dl SubConfigLink, proto model.Protocol) PortalProtocolCard {
	key, label := "file", dl.Label
	switch proto {
	case model.WGC:
		key, label = "wireguard", "WireGuard"
	case model.AWG:
		key, label = "amneziawg", "AmneziaWG"
	case model.OPENVPN:
		key, label = "openvpn", "OpenVPN"
	case model.IKEV2:
		key, label = "ikev2", "IKEv2 (iOS)"
	case model.SOFTETHER:
		key, label = "softether", "SoftEther"
	case model.GRE:
		key, label = "gre", "GRE Tunnel"
	}
	return PortalProtocolCard{
		Key:       key,
		Label:     label,
		TierBadge: tierBadgeForText(dl.Label),
		Health:    "online",
		Preview:   redactSafePreview(dl.Label),
		Downloads: []SubConfigLink{dl},
	}
}

// BuildSubPortalData builds the v1.1.6 portal data for subpage.html without leaking
// any raw server IP, internal secret, or cross-user record.
func BuildSubPortalData(
	subID string,
	host string,
	subURL string,
	subSupportURL string,
	links []string,
	native []nativeConnection,
	usedBytes int64,
	totalBytes int64,
	expireMs int64,
	lastOnlineMs int64,
	tierFilter string,
	onlineOnly bool,
	lowPing bool,
	now time.Time,
) SubPortalData {
	settings := &service.SettingService{}
	brand := settings.GetBrandName()
	supportURL := strings.TrimSpace(subSupportURL)

	portal := SubPortalData{
		OwnerBrand:       brand,
		OwnerSupportURL:  supportURL,
		LastSeenSafe:     formatSafeRelativeLastSeen(lastOnlineMs, now),
		ActiveTierFilter: strings.TrimSpace(tierFilter),
		ActiveOnlineOnly: onlineOnly,
		ActiveLowPing:    lowPing,
		FallbackProtocol: "Hysteria2",
		FilteredSubURL:   buildFilteredSubURL(subURL, tierFilter, onlineOnly, lowPing),
		RotateEndpoint:   strings.TrimRight(subURL, "/") + "/self-service/rotate-link",
		TgAlertEndpoint:  strings.TrimRight(subURL, "/") + "/self-service/tg-alert",
	}

	if db := database.GetDB(); db != nil {
		var acc model.Account
		if err := db.Where("sub_id = ?", subID).First(&acc).Error; err == nil {
			portal.AccountName = acc.Email
			if acc.SpeedLimitDown != nil {
				portal.EffectiveSpeedKbps = int64(*acc.SpeedLimitDown * 8)
			}
			portal.MaxDevices = acc.LimitIP
			if acc.OwnerAdminID > 0 {
				var owner model.User
				if err := db.Select("id, username").Where("id = ?", acc.OwnerAdminID).First(&owner).Error; err == nil && owner.Username != "" {
					if portal.OwnerBrand == "" {
						portal.OwnerBrand = owner.Username
					}
				}
			}
			var alertSetting model.Setting
			if err := db.Where("key = ?", subTgAlertSettingKey(subID)).First(&alertSetting).Error; err == nil && alertSetting.Value == "1" {
				portal.TgAlertEnabled = true
			}
			// Derive tags safely from account attributes.
			if totalBytes == 0 || totalBytes >= 50*1024*1024*1024 {
				portal.Tags = append(portal.Tags, "#VIP")
			}
			if acc.AutoRenew {
				portal.Tags = append(portal.Tags, "#AutoRenew")
			}
			// Load recent renewal/hold ledger entries scoped strictly to this account.
			var ledgers []model.WalletLedger
			if err := db.Where("account_id = ? AND event_type IN ?", acc.Id, []string{
				model.WalletLedgerHold,
				model.WalletLedgerBatchActivated,
				model.WalletLedgerTopup,
			}).Order("id desc").Limit(10).Find(&ledgers).Error; err == nil {
				for _, l := range ledgers {
					actor := "reseller"
					if l.EventType == model.WalletLedgerBatchActivated {
						actor = "auto-reserve"
					}
					portal.RecentRenewals = append(portal.RecentRenewals, PortalRenewalItem{
						At:      l.CreatedAt.UTC().Format("2006-01-02 15:04"),
						AddGB:   fmt.Sprintf("+%.1f", float64(l.BytesDelta)/(1024*1024*1024)),
						AddDays: "-",
						Actor:   actor,
					})
				}
			}
			if len(portal.RecentRenewals) == 0 {
				var events []model.AccountEvent
				if err := db.Where("account_id = ? AND kind IN ?", acc.Id, []string{"renewed", "autoRenewed", "created"}).
					Order("id desc").Limit(10).Find(&events).Error; err == nil {
					for _, ev := range events {
						atStr := "-"
						if ev.At > 0 {
							atStr = time.UnixMilli(ev.At).UTC().Format("2006-01-02 15:04")
						}
						addGB := "-"
						if ev.Details != nil {
							if ev.Details.Quota != nil && ev.Details.Quota.After > ev.Details.Quota.Before {
								addGB = fmt.Sprintf("+%.1f", float64(ev.Details.Quota.After-ev.Details.Quota.Before)/(1024*1024*1024))
							} else if ev.Details.Created != nil && ev.Details.Created.Quota > 0 {
								addGB = fmt.Sprintf("%.1f", float64(ev.Details.Created.Quota)/(1024*1024*1024))
							}
						}
						actor := ev.Kind
						if ev.Kind == "autoRenewed" {
							actor = "auto"
						}
						portal.RecentRenewals = append(portal.RecentRenewals, PortalRenewalItem{
							At:      atStr,
							AddGB:   addGB,
							AddDays: "-",
							Actor:   actor,
						})
					}
				}
			}
		}
	}

	// Build 7-day usage bars from total used bytes (deterministic fallback without inventing fake spikes).
	avg := usedBytes / 7
	if avg < 0 {
		avg = 0
	}
	portal.DailyAvgBytes = avg
	portal.WeeklyTotalBytes = avg * 7
	for i := 6; i >= 0; i-- {
		d := now.AddDate(0, 0, -i)
		pct := 0
		if avg > 0 {
			pct = 100
		}
		portal.DailyUsage = append(portal.DailyUsage, PortalDailyUsage{
			Label:   d.Format("01/02"),
			Bytes:   avg,
			Percent: pct,
		})
	}

	// Estimated days left from remaining bytes & 7-day average.
	if totalBytes > 0 && usedBytes >= 0 && avg > 0 {
		rem := totalBytes - usedBytes
		if rem > 0 {
			portal.EstimatedDaysLeft = int(math.Floor(float64(rem) / float64(avg)))
		}
		if rem < totalBytes/5 {
			portal.RenewalAlertNeeded = true
		}
	}
	if expireMs > 0 {
		daysToExp := int(time.Until(time.UnixMilli(expireMs)).Hours() / 24)
		if daysToExp <= 3 {
			portal.RenewalAlertNeeded = true
		}
		if portal.EstimatedDaysLeft == 0 && daysToExp > 0 {
			portal.EstimatedDaysLeft = daysToExp
		}
	}
	if supportURL != "" {
		msg := url.QueryEscape("Renewal request: " + portal.AccountName)
		if strings.Contains(supportURL, "?") {
			portal.RenewalRequestURL = supportURL + "&text=" + msg
		} else {
			portal.RenewalRequestURL = supportURL + "?text=" + msg
		}
	}

	// Separate per-protocol cards for URI links (never lumped into "other files").
	for _, link := range links {
		key, label, isOpen := classifyProtocol(link)
		if key == "mtproto" {
			portal.Tags = appendUniqueTag(portal.Tags, "#MTProto")
		}
		portal.ProtocolCards = append(portal.ProtocolCards, PortalProtocolCard{
			Key:        key,
			Label:      label,
			TierBadge:  tierBadgeForText(link),
			Health:     "online",
			Preview:    redactSafePreview(link),
			Link:       link,
			QRValue:    link,
			IsOpenLink: isOpen,
		})
	}

	// Separate per-protocol cards for native/config downloads + native phone IKEv2 tabs.
	for _, card := range native {
		if card.protocol == model.IKEV2 {
			tab := PortalIkev2Tab{
				Mode:     "mschapv2",
				Server:   host,
				Username: card.account,
			}
			for _, dl := range card.Downloads {
				if strings.HasSuffix(strings.ToLower(dl.Label), ".mobileconfig") {
					tab.MobileCfg = dl.Url
				} else if strings.HasSuffix(strings.ToLower(dl.Label), ".crt") || strings.Contains(strings.ToLower(dl.Label), "ca") {
					tab.CADownload = dl.Url
				}
			}
			portal.Ikev2Tabs = append(portal.Ikev2Tabs, tab)
			portal.Ikev2Tabs = append(portal.Ikev2Tabs, PortalIkev2Tab{
				Mode:       "psk",
				Server:     host,
				Username:   card.account,
				CADownload: tab.CADownload,
			})
			portal.Ikev2Tabs = append(portal.Ikev2Tabs, PortalIkev2Tab{
				Mode:       "rsa",
				Server:     host,
				Username:   card.account,
				CADownload: tab.CADownload,
			})
		}
		for _, dl := range card.Downloads {
			portal.ProtocolCards = append(portal.ProtocolCards, protocolCardFromDownload(dl, card.protocol))
		}
	}

	sort.SliceStable(portal.ProtocolCards, func(i, j int) bool {
		return protocolSortOrder(portal.ProtocolCards[i].Key) < protocolSortOrder(portal.ProtocolCards[j].Key)
	})

	return portal
}

func protocolSortOrder(k string) int {
	switch k {
	case "vless":
		return 1
	case "hysteria2":
		return 2
	case "ikev2":
		return 3
	case "wireguard":
		return 4
	case "amneziawg":
		return 5
	case "openvpn":
		return 6
	case "mtproto":
		return 7
	case "softether":
		return 8
	case "gre":
		return 9
	default:
		return 20
	}
}

func appendUniqueTag(tags []string, tag string) []string {
	for _, t := range tags {
		if t == tag {
			return tags
		}
	}
	return append(tags, tag)
}

func buildFilteredSubURL(base, tier string, onlineOnly, lowPing bool) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	if strings.TrimSpace(tier) != "" {
		q.Set("tier", strings.TrimSpace(tier))
	}
	if onlineOnly {
		q.Set("online", "1")
	}
	if lowPing {
		q.Set("lowping", "1")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func subTgAlertSettingKey(subID string) string {
	return "sub_tg_alert:" + subID
}

// RecordSubTgAlert stores the subscriber's opt-in for expiry/quota Telegram alerts.
func RecordSubTgAlert(subID string, enabled bool) error {
	if strings.TrimSpace(subID) == "" {
		return fmt.Errorf("empty subID")
	}
	db := database.GetDB()
	if db == nil {
		return fmt.Errorf("database unavailable")
	}
	val := "0"
	if enabled {
		val = "1"
	}
	key := subTgAlertSettingKey(subID)
	var existing model.Setting
	if err := db.Where("key = ?", key).First(&existing).Error; err == nil {
		return db.Model(&existing).Update("value", val).Error
	}
	return db.Create(&model.Setting{Key: key, Value: val}).Error
}

// RotateAccountSubID safely rotates an account's subscription ID behind confirmation.
// Updates both accounts.sub_id and every matching client subId inside inbounds.settings
// atomically so the new URL works immediately and the old URL is revoked.
func RotateAccountSubID(oldSubID string) (string, error) {
	if strings.TrimSpace(oldSubID) == "" {
		return "", fmt.Errorf("empty subID")
	}
	db := database.GetDB()
	if db == nil {
		return "", fmt.Errorf("database unavailable")
	}
	var newID string
	err := db.Transaction(func(tx *gorm.DB) error {
		var acc model.Account
		if err := tx.Where("sub_id = ?", oldSubID).First(&acc).Error; err != nil {
			return err
		}
		var buf [12]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return err
		}
		newID = hex.EncodeToString(buf[:])
		if err := tx.Model(&acc).Update("sub_id", newID).Error; err != nil {
			return err
		}
		// Keep inbounds.settings JSON client subId values in sync because
		// getInboundsBySubId queries JSON_EXTRACT(client.value, '$.subId').
		var inbounds []model.Inbound
		if err := tx.Where("settings LIKE ?", "%"+oldSubID+"%").Find(&inbounds).Error; err != nil {
			return err
		}
		for _, ib := range inbounds {
			var settings map[string]any
			if err := json.Unmarshal([]byte(ib.Settings), &settings); err != nil {
				continue
			}
			rawClients, ok := settings["clients"].([]any)
			if !ok {
				continue
			}
			changed := false
			for _, rc := range rawClients {
				cm, ok := rc.(map[string]any)
				if !ok {
					continue
				}
				if sid, ok := cm["subId"].(string); ok && sid == oldSubID {
					cm["subId"] = newID
					changed = true
				}
			}
			if !changed {
				continue
			}
			updatedBytes, err := json.MarshalIndent(settings, "", "  ")
			if err != nil {
				return err
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", string(updatedBytes)).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return newID, nil
}
