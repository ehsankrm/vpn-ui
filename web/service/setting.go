package service

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/util/random"
	"github.com/mhsanaei/3x-ui/v2/web/entity"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

//go:embed config.json
var xrayTemplateConfig string

const defaultOutboundTestURL = "https://www.google.com/generate_204"

var defaultValueMap = map[string]string{
	"radiusSecret":                 "",
	clientActivityOnlineGeoKey:    "false",
	"xrayTemplateConfig":          xrayTemplateConfig,
	"webListen":                   "",
	"webDomain":                   "",
	"webPort":                     "2083",
	"webCertFile":                 "",
	"webKeyFile":                  "",
	"secret":                      random.Seq(32),
	"webBasePath":                 "/",
	"sessionMaxAge":               "360",
	"pageSize":                    "25",
	"expireDiff":                  "0",
	"trafficDiff":                 "0",
	"remarkModel":                 "-ieo",
	"serverName":                  "",
	"brandName":                   "",
	"timeLocation":                "Local",
	"tgBotEnable":                 "false",
	"tgBotToken":                  "",
	"tgBotProxy":                  "",
	"tgBotAPIServer":              "",
	"tgQuotaWarningGB":            "1",
	"tgExpiryWarningDays":         "1",
	"tgSupportUsername":           "",
	"tgBrandName":                 "",
	"tgBrandAdvertisement":        "",
	"tgBotChatId":                 "",
	"tgRunTime":                   "@daily",
	"tgBotBackup":                 "false",
	"tgBotLoginNotify":            "true",
	"tgCpu":                       "80",
	"tgLang":                      "en-US",
	"twoFactorEnable":             "false",
	"twoFactorToken":              "",
	"systemdServiceName":          "vpn-ui",
	"subEnable":                   "false",
	"subJsonEnable":               "false",
	"subTitle":                    "",
	"subSupportUrl":               "",
	"subProfileUrl":               "",
	"subAnnounce":                 "",
	"subEnableRouting":            "true",
	"subRoutingRules":             "",
	"subListen":                   "",
	"subPort":                     "2097",
	"subPath":                     "/sub/",
	"subDomain":                   "",
	"subCertFile":                 "",
	"subKeyFile":                  "",
	"subUpdates":                  "12",
	"subEncrypt":                  "true",
	"subShowInfo":                 "true",
	"subURI":                      "",
	"subJsonPath":                 "/json/",
	"subJsonURI":                  "",
	"subClashEnable":              "true",
	"subClashPath":                "/clash/",
	"subClashURI":                 "",
	"subJsonFragment":             "",
	"subJsonNoises":               "",
	"subJsonMux":                  "",
	"subJsonRules":                "",
	"datepicker":                  "gregorian",
	"warp":                        "",
	"nord":                        "",
	"externalTrafficInformEnable": "false",
	"externalTrafficInformURI":    "",
	"xrayOutboundTestUrl":         defaultOutboundTestURL,
	"geofileAutoUpdate":           "true",
	// Serve the pre-redesign inbound dialog instead of the rail one. Panel-wide,
	// not per browser: operators asked for it back for their whole team, and a
	// preference each admin had to find and flip on every device they use is not
	// the thing that was asked for. Off means the current form.
	"legacyInboundForm": "false",

	// LDAP defaults
	"ldapEnable":            "false",
	"ldapHost":              "",
	"ldapPort":              "389",
	"ldapUseTLS":            "false",
	"ldapBindDN":            "",
	"ldapPassword":          "",
	"ldapBaseDN":            "",
	"ldapUserFilter":        "(objectClass=person)",
	"ldapUserAttr":          "mail",
	"ldapVlessField":        "vless_enabled",
	"ldapSyncCron":          "@every 1m",
	"ldapFlagField":         "",
	"ldapTruthyValues":      "true,1,yes,on",
	"ldapInvertFlag":        "false",
	"ldapInboundTags":       "",
	"ldapAutoCreate":        "false",
	"ldapAutoDelete":        "false",
	"ldapDefaultTotalGB":    "0",
	"ldapDefaultExpiryDays": "0",
	"ldapDefaultLimitIP":    "0",
	"vpnProvisioned":        "false",
	"provisionedProtocols":  "",
	// The version an in-panel self-update replaced, written just before the
	// restart and cleared by the first super admin to be told about it. See
	// SettingService.TakePanelUpdatedFrom.
	"panelUpdatedFrom": "",
	// Where that update's pre-swap database snapshot was written, so the notice can
	// point the operator at it. Cleared alongside panelUpdatedFrom.
	"panelUpdateBackupPath": "",
	// Marks that the one-time grant of PermAccessOverview to the admins who
	// predate that bit has run. See AdminService.MigrationOverviewAccess.
	"overviewAccessBackfilled": "false",
	// Operator-configured SSH egress tunnels (JSON array); see web/service/sshoutbound.go.
	"sshOutbounds": "",
	// Operator-configured VPN client tunnels used as egress (JSON array); see
	// web/service/vpnoutbound.go. Declared here because getString treats a key absent
	// from this map as an ERROR rather than as "unset": until the first save writes a
	// row, every read of an undeclared key comes back as a failure, and the reader can
	// no longer tell "no tunnels configured" from "the settings table is unreadable".
	"vpnOutbounds": "",
	// Operator edits to the generated daemon configs, as a JSON object keyed
	// "<core>:<inboundId>:<file>"; see web/service/coreconfig.go. ONE declared key
	// holds them ALL for the same reason as the two above, only more sharply: a
	// per-file key (openvpn:12:server-udp.conf) is not knowable up front, and
	// getString treats a key missing from this map as an ERROR rather than as unset,
	// so every read before the first save would come back as a failure.
	"coreConfigOverrides": "",
}

// SettingService provides business logic for application settings management.
// It handles configuration storage, retrieval, and validation for all system settings.
type SettingService struct{}

// GetBrandName is presentation only. Protocol identities, paths and service names
// retain their stable technical values when an operator changes their brand.
func (s *SettingService) GetBrandName() string {
	if database.GetDB() == nil {
		return "VPN-UI"
	}
	name, err := s.getString("brandName")
	if err != nil || strings.TrimSpace(name) == "" {
		return "VPN-UI"
	}
	return strings.TrimSpace(name)
}

func (s *SettingService) GetDefaultJSONConfig() (any, error) {
	var jsonData any
	err := json.Unmarshal([]byte(xrayTemplateConfig), &jsonData)
	if err != nil {
		return nil, err
	}
	return jsonData, nil
}

var allSettingFields = reflect.TypeFor[entity.AllSetting]()

var allSettingKeys = func() []string {
	keys := make([]string, allSettingFields.NumField())
	for i := range keys {
		keys[i] = allSettingFields.Field(i).Tag.Get("json")
	}
	return keys
}()

func readSettings(db *gorm.DB, keys []string) (map[string]model.Setting, error) {
	var rows []model.Setting
	if err := db.Where("key IN ?", keys).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	settings := make(map[string]model.Setting, len(rows))
	for _, row := range rows {
		// Older databases can contain duplicate keys. Match the single-key reader.
		if _, exists := settings[row.Key]; !exists {
			settings[row.Key] = row
		}
	}
	return settings, nil
}

func (s *SettingService) GetAllSetting() (*entity.AllSetting, error) {
	rows, err := readSettings(database.GetDB(), allSettingKeys)
	if err != nil {
		return nil, err
	}
	return decodeAllSetting(rows)
}

func decodeAllSetting(rows map[string]model.Setting) (*entity.AllSetting, error) {
	all := &entity.AllSetting{}
	fields := reflect.ValueOf(all).Elem()
	for i, key := range allSettingKeys {
		value, hasDefault := defaultValueMap[key]
		if row, exists := rows[key]; exists {
			value = row.Value
		} else if !hasDefault {
			continue
		}
		field := fields.Field(i)
		switch field.Kind() {
		case reflect.Int:
			n, err := strconv.Atoi(value)
			if err != nil {
				return nil, err
			}
			field.SetInt(int64(n))
		case reflect.String:
			field.SetString(value)
		case reflect.Bool:
			field.SetBool(value == "true")
		default:
			return nil, common.NewErrorf("unknown field %v type %v", key, field.Kind())
		}
	}
	return all, nil
}

func (s *SettingService) ResetSettings() error {
	db := database.GetDB()
	err := db.Where("1 = 1").Delete(model.Setting{}).Error
	if err != nil {
		return err
	}
	return db.Model(model.User{}).
		Where("1 = 1").Error
}

func (s *SettingService) getSetting(key string) (*model.Setting, error) {
	return findSetting(database.GetDB(), key)
}

func findSetting(db *gorm.DB, key string) (*model.Setting, error) {
	setting := &model.Setting{}
	err := db.Model(model.Setting{}).Where("key = ?", key).First(setting).Error
	if err != nil {
		return nil, err
	}
	return setting, nil
}

func (s *SettingService) saveSetting(key string, value string) error {
	return saveSetting(database.GetDB(), key, value)
}

func saveSetting(db *gorm.DB, key, value string) error {
	setting, err := findSetting(db, key)
	if database.IsNotFound(err) {
		return db.Create(&model.Setting{
			Key:   key,
			Value: value,
		}).Error
	} else if err != nil {
		return err
	}
	setting.Key = key
	setting.Value = value
	return db.Save(setting).Error
}

func (s *SettingService) getString(key string) (string, error) {
	setting, err := s.getSetting(key)
	if database.IsNotFound(err) {
		value, ok := defaultValueMap[key]
		if !ok {
			return "", common.NewErrorf("key <%v> not in defaultValueMap", key)
		}
		return value, nil
	} else if err != nil {
		return "", err
	}
	return setting.Value, nil
}

func (s *SettingService) setString(key string, value string) error {
	return s.saveSetting(key, value)
}

func (s *SettingService) getBool(key string) (bool, error) {
	str, err := s.getString(key)
	if err != nil {
		return false, err
	}
	return strconv.ParseBool(str)
}

func (s *SettingService) setBool(key string, value bool) error {
	return s.setString(key, strconv.FormatBool(value))
}

func (s *SettingService) getInt(key string) (int, error) {
	str, err := s.getString(key)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(str)
}

func (s *SettingService) setInt(key string, value int) error {
	return s.setString(key, strconv.Itoa(value))
}

func (s *SettingService) GetXrayConfigTemplate() (string, error) {
	return s.getString("xrayTemplateConfig")
}

func (s *SettingService) GetXrayOutboundTestUrl() (string, error) {
	value, err := s.getString("xrayOutboundTestUrl")
	if err != nil {
		return "", err
	}
	value = strings.TrimSpace(value)
	if !validOutboundTestURL(value) {
		return defaultOutboundTestURL, nil
	}
	return value, nil
}

func validOutboundTestURL(value string) bool {
	target, err := url.Parse(value)
	return err == nil && target.Hostname() != "" && target.User == nil &&
		(target.Scheme == "http" || target.Scheme == "https")
}

func (s *SettingService) GetListen() (string, error) {
	return s.getString("webListen")
}

func (s *SettingService) SetListen(ip string) error {
	return s.setString("webListen", ip)
}

func (s *SettingService) GetWebDomain() (string, error) {
	return s.getString("webDomain")
}

func (s *SettingService) GetTgBotToken() (string, error) {
	return s.getString("tgBotToken")
}

func (s *SettingService) SetTgBotToken(token string) error {
	return s.setString("tgBotToken", token)
}

func (s *SettingService) GetTgBotProxy() (string, error) {
	return s.getString("tgBotProxy")
}

func (s *SettingService) SetTgBotProxy(token string) error {
	return s.setString("tgBotProxy", token)
}

func (s *SettingService) GetTgBotAPIServer() (string, error) {
	return s.getString("tgBotAPIServer")
}

func (s *SettingService) SetTgBotAPIServer(token string) error {
	return s.setString("tgBotAPIServer", token)
}

func (s *SettingService) GetTgBotChatId() (string, error) {
	return s.getString("tgBotChatId")
}

func (s *SettingService) SetTgBotChatId(chatIds string) error {
	return s.setString("tgBotChatId", chatIds)
}

func (s *SettingService) GetTgbotEnabled() (bool, error) {
	return s.getBool("tgBotEnable")
}

func (s *SettingService) SetTgbotEnabled(value bool) error {
	return s.setBool("tgBotEnable", value)
}

// ParseTelegramSchedule accepts Linux crontab, legacy expressions with seconds, and descriptors.
func ParseTelegramSchedule(value string) (cron.Schedule, error) {
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		value = "@daily"
	}
	if (strings.HasPrefix(value, "TZ=") || strings.HasPrefix(value, "CRON_TZ=")) && !strings.Contains(value, " ") {
		return nil, fmt.Errorf("missing cron expression after time zone")
	}
	parser := cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
	return parser.Parse(value)
}

func (s *SettingService) GetTgbotRuntime() (string, error) {
	return s.getString("tgRunTime")
}

func (s *SettingService) SetTgbotRuntime(time string) error {
	return s.setString("tgRunTime", time)
}

func (s *SettingService) GetTgBotBackup() (bool, error) {
	return s.getBool("tgBotBackup")
}

func (s *SettingService) GetTgBotLoginNotify() (bool, error) {
	return s.getBool("tgBotLoginNotify")
}

func (s *SettingService) GetTgCpu() (int, error) {
	return s.getInt("tgCpu")
}

func (s *SettingService) GetTgLang() (string, error) {
	return s.getString("tgLang")
}

func (s *SettingService) GetTwoFactorEnable() (bool, error) {
	return s.getBool("twoFactorEnable")
}

func (s *SettingService) SetTwoFactorEnable(value bool) error {
	return s.setBool("twoFactorEnable", value)
}

// GetVpnProvisioned reports whether the VPN backend has been provisioned via the
// Core Settings "Initialize Setup" flow. Any error (missing key, parse) is
// treated as not-provisioned so a fresh install shows the setup call-to-action.
func (s *SettingService) GetVpnProvisioned() bool {
	v, err := s.getBool("vpnProvisioned")
	if err != nil {
		return false
	}
	return v
}

// SetVpnProvisioned persists whether the VPN backend has been provisioned.
func (s *SettingService) SetVpnProvisioned(value bool) error {
	return s.setBool("vpnProvisioned", value)
}

// GetOverviewAccessBackfilled reports whether the one-time PermAccessOverview grant
// has already run on this install. A read error is treated as "already done" so a
// broken settings table can never re-grant a permission an operator revoked; the
// backfill exists to preserve the old behaviour once, not to keep restoring it.
func (s *SettingService) GetOverviewAccessBackfilled() bool {
	v, err := s.getBool("overviewAccessBackfilled")
	if err != nil {
		return true
	}
	return v
}

// SetOverviewAccessBackfilled records that the one-time grant has run.
func (s *SettingService) SetOverviewAccessBackfilled(value bool) error {
	return s.setBool("overviewAccessBackfilled", value)
}

// SetPanelUpdatedFrom records the version an in-panel self-update is replacing.
// Written immediately before the restart, so the binary that comes up can tell a
// self-update apart from any other restart and say what it upgraded from.
func (s *SettingService) SetPanelUpdatedFrom(version string) error {
	return s.setString("panelUpdatedFrom", version)
}

// TakePanelUpdatedFrom returns the version the last in-panel self-update replaced
// and clears the record, so the news is delivered exactly once.
//
// Reading and clearing are one operation on purpose: a plain getter would leave
// the flag set and re-announce the same update on every dashboard load until
// something else cleared it. Empty means no self-update is pending announcement,
// which is the state after any ordinary restart.
//
// Not atomic against a concurrent caller, and it does not need to be: the worst
// case is two browser tabs owned by the same super admin both showing the notice,
// and the route that reaches this is super-admin only.
func (s *SettingService) TakePanelUpdatedFrom() string {
	from, err := s.getString("panelUpdatedFrom")
	if err != nil || from == "" {
		return ""
	}
	if err := s.setString("panelUpdatedFrom", ""); err != nil {
		// Report it anyway: an undeliverable clear is a repeated notice, which is
		// better than swallowing the one the operator was waiting for.
		logger.Warning("panel update: clearing panelUpdatedFrom failed:", err)
	}
	return from
}

// SetPanelUpdateBackupPath records where the pre-update database snapshot landed,
// so the binary that comes up can tell the operator their old data is still there.
//
// Empty is a meaningful value and must still be written: the snapshot is
// best-effort, and skipping the write on failure would leave the PREVIOUS update's
// path in place to be announced as this one's.
func (s *SettingService) SetPanelUpdateBackupPath(path string) error {
	return s.setString("panelUpdateBackupPath", path)
}

// TakePanelUpdateBackupPath returns the pre-update snapshot's path and clears the
// record, for the same reason TakePanelUpdatedFrom does: the notice is delivered
// once, and it is the companion of that flag.
func (s *SettingService) TakePanelUpdateBackupPath() string {
	path, err := s.getString("panelUpdateBackupPath")
	if err != nil || path == "" {
		return ""
	}
	if err := s.setString("panelUpdateBackupPath", ""); err != nil {
		logger.Warning("panel update: clearing panelUpdateBackupPath failed:", err)
	}
	return path
}

// provisionedNone is the sentinel written when the host is deliberately
// provisioned for NO cores (every core uninstalled).
//
// It exists because "" cannot mean two different things. The stored value
// defaults to "" for an install that predates per-core tracking, and that case
// is credited with provisionBaseline. Writing "" for "the operator removed
// everything" would collide with it and silently resurrect L2TP, PPTP, OpenVPN
// and OpenConnect as installed the moment the last core was removed.
const provisionedNone = "none"

// GetProvisionedProtocols returns the VPN cores the host is provisioned for, as
// recorded by SetProvisionedProtocols. Empty both when never recorded and when
// recorded as none; use HasRecordedProvisionedProtocols to tell those apart.
func (s *SettingService) GetProvisionedProtocols() []string {
	v, err := s.getString("provisionedProtocols")
	if err != nil || strings.TrimSpace(v) == provisionedNone {
		return nil
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// HasRecordedProvisionedProtocols reports whether this install has ever recorded
// its core set, that is, whether the empty result above means "none, and we know
// it" rather than "we have no idea".
func (s *SettingService) HasRecordedProvisionedProtocols() bool {
	v, err := s.getString("provisionedProtocols")
	return err == nil && strings.TrimSpace(v) != ""
}

// SetProvisionedProtocols records (comma-separated) the VPN cores the host is
// provisioned for. Called after a setup run and after an uninstall, so the two
// always agree on what is installed.
func (s *SettingService) SetProvisionedProtocols(list []string) error {
	joined := strings.Join(list, ",")
	if strings.TrimSpace(joined) == "" {
		joined = provisionedNone
	}
	return s.setString("provisionedProtocols", joined)
}

// GetSystemdServiceName returns the configured systemd unit name for the panel.
func (s *SettingService) GetSystemdServiceName() (string, error) {
	return s.getString("systemdServiceName")
}

// SetSystemdServiceName persists the systemd unit name for the panel.
func (s *SettingService) SetSystemdServiceName(value string) error {
	return s.setString("systemdServiceName", value)
}

// GetServerName returns the operator's own label for this server. Empty is the
// default and means the overview falls back to the host it was reached on.
//
// Deliberately NOT part of AllSetting: that struct is bound wholesale from the
// settings form, so a field the form does not post is written back as its zero
// value. A label edited from the overview would be wiped by the next unrelated
// save on the settings page.
func (s *SettingService) GetServerName() (string, error) {
	return s.getString("serverName")
}

// SetServerName persists the operator's label for this server. Empty clears it.
func (s *SettingService) SetServerName(value string) error {
	return s.setString("serverName", value)
}

func (s *SettingService) GetTwoFactorToken() (string, error) {
	return s.getString("twoFactorToken")
}

func (s *SettingService) SetTwoFactorToken(value string) error {
	return s.setString("twoFactorToken", value)
}

func (s *SettingService) GetPort() (int, error) {
	return s.getInt("webPort")
}

func (s *SettingService) SetPort(port int) error {
	return s.setInt("webPort", port)
}

func (s *SettingService) SetCertFile(webCertFile string) error {
	return s.setString("webCertFile", webCertFile)
}

func (s *SettingService) GetCertFile() (string, error) {
	return s.getString("webCertFile")
}

func (s *SettingService) SetKeyFile(webKeyFile string) error {
	return s.setString("webKeyFile", webKeyFile)
}

func (s *SettingService) GetKeyFile() (string, error) {
	return s.getString("webKeyFile")
}

func (s *SettingService) GetExpireDiff() (int, error) {
	return s.getInt("expireDiff")
}

func (s *SettingService) GetTrafficDiff() (int, error) {
	return s.getInt("trafficDiff")
}

func (s *SettingService) GetSessionMaxAge() (int, error) {
	return s.getInt("sessionMaxAge")
}

func (s *SettingService) GetRemarkModel() (string, error) {
	return s.getString("remarkModel")
}

func (s *SettingService) GetSecret() ([]byte, error) {
	secret, err := s.getString("secret")
	if secret == defaultValueMap["secret"] {
		err := s.saveSetting("secret", secret)
		if err != nil {
			logger.Warning("save secret failed:", err)
		}
	}
	return []byte(secret), err
}

func (s *SettingService) SetBasePath(basePath string) error {
	if !strings.HasPrefix(basePath, "/") {
		basePath = "/" + basePath
	}
	if !strings.HasSuffix(basePath, "/") {
		basePath += "/"
	}
	return s.setString("webBasePath", basePath)
}

func (s *SettingService) GetBasePath() (string, error) {
	basePath, err := s.getString("webBasePath")
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(basePath, "/") {
		basePath = "/" + basePath
	}
	if !strings.HasSuffix(basePath, "/") {
		basePath += "/"
	}
	return basePath, nil
}

func (s *SettingService) GetTimeLocation() (*time.Location, error) {
	l, err := s.getString("timeLocation")
	if err != nil {
		return nil, err
	}
	location, err := time.LoadLocation(l)
	if err != nil {
		defaultLocation := defaultValueMap["timeLocation"]
		logger.Errorf("location <%v> not exist, using default location: %v", l, defaultLocation)
		location, err = time.LoadLocation(defaultLocation)
		if err != nil {
			logger.Errorf("failed to load default location, using UTC: %v", err)
			return time.UTC, nil
		}
		return location, nil
	}
	return location, nil
}

func (s *SettingService) GetSubEnable() (bool, error) {
	return s.getBool("subEnable")
}

func (s *SettingService) GetSubJsonEnable() (bool, error) {
	return s.getBool("subJsonEnable")
}

func (s *SettingService) GetSubTitle() (string, error) {
	return s.getString("subTitle")
}

func (s *SettingService) GetSubSupportUrl() (string, error) {
	return s.getString("subSupportUrl")
}

func (s *SettingService) GetSubProfileUrl() (string, error) {
	return s.getString("subProfileUrl")
}

func (s *SettingService) GetSubAnnounce() (string, error) {
	return s.getString("subAnnounce")
}

func (s *SettingService) GetSubEnableRouting() (bool, error) {
	return s.getBool("subEnableRouting")
}

func (s *SettingService) GetSubRoutingRules() (string, error) {
	return s.getString("subRoutingRules")
}

func (s *SettingService) GetSubListen() (string, error) {
	return s.getString("subListen")
}

func (s *SettingService) GetSubPort() (int, error) {
	return s.getInt("subPort")
}

func (s *SettingService) GetSubPath() (string, error) {
	return s.getString("subPath")
}

func (s *SettingService) GetSubJsonPath() (string, error) {
	return s.getString("subJsonPath")
}

func (s *SettingService) GetSubDomain() (string, error) {
	return s.getString("subDomain")
}

func (s *SettingService) SetSubCertFile(subCertFile string) error {
	return s.setString("subCertFile", subCertFile)
}

func (s *SettingService) GetSubCertFile() (string, error) {
	return s.getString("subCertFile")
}

func (s *SettingService) SetSubKeyFile(subKeyFile string) error {
	return s.setString("subKeyFile", subKeyFile)
}

func (s *SettingService) GetSubKeyFile() (string, error) {
	return s.getString("subKeyFile")
}

func (s *SettingService) GetSubUpdates() (string, error) {
	return s.getString("subUpdates")
}

func (s *SettingService) GetSubEncrypt() (bool, error) {
	return s.getBool("subEncrypt")
}

func (s *SettingService) GetSubShowInfo() (bool, error) {
	return s.getBool("subShowInfo")
}

func (s *SettingService) GetPageSize() (int, error) {
	return s.getInt("pageSize")
}

func (s *SettingService) GetSubURI() (string, error) {
	return s.getString("subURI")
}

func (s *SettingService) GetSubJsonURI() (string, error) {
	return s.getString("subJsonURI")
}

func (s *SettingService) GetSubClashEnable() (bool, error) {
	return s.getBool("subClashEnable")
}

func (s *SettingService) GetSubClashPath() (string, error) {
	return s.getString("subClashPath")
}

func (s *SettingService) GetSubClashURI() (string, error) {
	return s.getString("subClashURI")
}

func (s *SettingService) GetSubJsonFragment() (string, error) {
	return s.getString("subJsonFragment")
}

func (s *SettingService) GetSubJsonNoises() (string, error) {
	return s.getString("subJsonNoises")
}

func (s *SettingService) GetSubJsonMux() (string, error) {
	return s.getString("subJsonMux")
}

func (s *SettingService) GetSubJsonRules() (string, error) {
	return s.getString("subJsonRules")
}

func (s *SettingService) GetDatepicker() (string, error) {
	return s.getString("datepicker")
}

func (s *SettingService) GetWarp() (string, error) {
	return s.getString("warp")
}

func (s *SettingService) SetWarp(data string) error {
	return s.setString("warp", data)
}

func (s *SettingService) GetNord() (string, error) {
	return s.getString("nord")
}

func (s *SettingService) SetNord(data string) error {
	return s.setString("nord", data)
}

func (s *SettingService) GetExternalTrafficInformEnable() (bool, error) {
	return s.getBool("externalTrafficInformEnable")
}

func (s *SettingService) SetExternalTrafficInformEnable(value bool) error {
	return s.setBool("externalTrafficInformEnable", value)
}

func (s *SettingService) GetExternalTrafficInformURI() (string, error) {
	return s.getString("externalTrafficInformURI")
}

func (s *SettingService) SetExternalTrafficInformURI(InformURI string) error {
	return s.setString("externalTrafficInformURI", InformURI)
}

// GetIpLimitEnable reports whether the panel offers the per-client IP Limit controls.
// Always true, and kept as a (bool, error) getter so its callers and the settings map
// that publishes "ipLimitEnable" to the UI are unchanged.
//
// It used to derive from the Xray access log path, back when the limit was enforced by
// scraping that log and handing the offending address to fail2ban. Since the shipped
// template sets "access": "none" (config.json), that made the entire IP Limit UI
// invisible on a default install: the feature was off unless an operator first turned on
// a log they had no reason to connect to it. Enforcement now happens inside the core,
// which reads each account's cap from the speedlimits.json sidecar and never looks at the
// access log, so there is nothing left to gate on. A client's own limit of 0 already
// means "no cap" for that client, which is the real off switch.
func (s *SettingService) GetIpLimitEnable() (bool, error) {
	return true, nil
}

// GetGeofileAutoUpdate reports whether the panel refreshes the built-in geo data
// files on its own. On by default: routing rules that name a geosite/geoip
// category go stale silently - the file still parses, so nothing errors, the
// categories are just months out of date.
//
// Deliberately NOT part of entity.AllSetting, for the same reason GetServerName
// is not: AllSetting is bound wholesale from the Settings form, so a key that
// lives outside that form would be written back as false by the next unrelated
// Settings save. It is read through GetDefaultSettings and written by its own
// route on the server controller.
func (s *SettingService) GetGeofileAutoUpdate() (bool, error) {
	return s.getBool("geofileAutoUpdate")
}

// SetGeofileAutoUpdate turns the periodic geo data refresh on or off.
func (s *SettingService) SetGeofileAutoUpdate(value bool) error {
	return s.setBool("geofileAutoUpdate", value)
}

// GetLegacyInboundForm reports whether the inbounds page should serve the old
// inbound dialog - one scrolling column at 520px - instead of the rail form that
// replaced it. Off by default; the panel ships the current form.
//
// Read where the inbounds PAGE is rendered rather than over XHR, because the
// answer decides which of the two form templates Go writes into the HTML. Asking
// afterwards would mean shipping both and letting Vue throw one away.
//
// Deliberately NOT part of entity.AllSetting, for the same reason
// GetGeofileAutoUpdate is not: AllSetting is bound wholesale from the Settings
// form, so a key outside that form is written back as false by the next unrelated
// Settings save.
func (s *SettingService) GetLegacyInboundForm() (bool, error) {
	return s.getBool("legacyInboundForm")
}

// SetLegacyInboundForm switches the whole panel between the old inbound dialog
// and the current one.
func (s *SettingService) SetLegacyInboundForm(value bool) error {
	return s.setBool("legacyInboundForm", value)
}

// GetLdapEnable returns whether LDAP is enabled.
func (s *SettingService) GetLdapEnable() (bool, error) {
	return s.getBool("ldapEnable")
}

func (s *SettingService) GetLdapHost() (string, error) {
	return s.getString("ldapHost")
}

func (s *SettingService) GetLdapPort() (int, error) {
	return s.getInt("ldapPort")
}

func (s *SettingService) GetLdapUseTLS() (bool, error) {
	return s.getBool("ldapUseTLS")
}

func (s *SettingService) GetLdapBindDN() (string, error) {
	return s.getString("ldapBindDN")
}

func (s *SettingService) GetLdapPassword() (string, error) {
	return s.getString("ldapPassword")
}

func (s *SettingService) GetLdapBaseDN() (string, error) {
	return s.getString("ldapBaseDN")
}

func (s *SettingService) GetLdapUserFilter() (string, error) {
	return s.getString("ldapUserFilter")
}

func (s *SettingService) GetLdapUserAttr() (string, error) {
	return s.getString("ldapUserAttr")
}

func (s *SettingService) GetLdapVlessField() (string, error) {
	return s.getString("ldapVlessField")
}

func (s *SettingService) GetLdapSyncCron() (string, error) {
	return s.getString("ldapSyncCron")
}

func (s *SettingService) GetLdapFlagField() (string, error) {
	return s.getString("ldapFlagField")
}

func (s *SettingService) GetLdapTruthyValues() (string, error) {
	return s.getString("ldapTruthyValues")
}

func (s *SettingService) GetLdapInvertFlag() (bool, error) {
	return s.getBool("ldapInvertFlag")
}

func (s *SettingService) GetLdapInboundTags() (string, error) {
	return s.getString("ldapInboundTags")
}

func (s *SettingService) GetLdapAutoCreate() (bool, error) {
	return s.getBool("ldapAutoCreate")
}

func (s *SettingService) GetLdapAutoDelete() (bool, error) {
	return s.getBool("ldapAutoDelete")
}

func (s *SettingService) GetLdapDefaultTotalGB() (int, error) {
	return s.getInt("ldapDefaultTotalGB")
}

func (s *SettingService) GetLdapDefaultExpiryDays() (int, error) {
	return s.getInt("ldapDefaultExpiryDays")
}

func (s *SettingService) GetLdapDefaultLimitIP() (int, error) {
	return s.getInt("ldapDefaultLimitIP")
}

func (s *SettingService) GetRadiusSecret() (string, error) {
	return s.getString("radiusSecret")
}

func (s *SettingService) SetRadiusSecret(secret string) error {
	return s.setString("radiusSecret", secret)
}

func (s *SettingService) UpdateAllSetting(allSetting *entity.AllSetting) error {
	return database.SnapshotTransaction(database.GetDB(), func(tx *gorm.DB) error {
		rows, err := readSettings(tx, allSettingKeys)
		if err != nil {
			return err
		}
		return writeAllSetting(tx, rows, allSetting)
	})
}

// EditAllSetting applies a partial edit against the same snapshot used for the save.
func (s *SettingService) EditAllSetting(edit func(*entity.AllSetting) error) (*entity.AllSetting, error) {
	var all *entity.AllSetting
	err := database.SnapshotTransaction(database.GetDB(), func(tx *gorm.DB) error {
		rows, err := readSettings(tx, allSettingKeys)
		if err != nil {
			return err
		}
		all, err = decodeAllSetting(rows)
		if err != nil {
			return err
		}
		if err := edit(all); err != nil {
			return err
		}
		return writeAllSetting(tx, rows, all)
	})
	return all, err
}

func writeAllSetting(tx *gorm.DB, rows map[string]model.Setting, all *entity.AllSetting) error {
	if err := all.CheckValid(); err != nil {
		return err
	}
	if all.TgRunTime != rows["tgRunTime"].Value {
		if _, err := ParseTelegramSchedule(all.TgRunTime); err != nil {
			return fmt.Errorf("invalid Telegram backup schedule: %w", err)
		}
	}
	fields := reflect.ValueOf(all).Elem()
	var missing []model.Setting
	for i, key := range allSettingKeys {
		value := fmt.Sprint(fields.Field(i).Interface())
		row, exists := rows[key]
		if !exists {
			missing = append(missing, model.Setting{Key: key, Value: value})
		} else if row.Value != value {
			if err := tx.Model(&model.Setting{}).Where("id = ?", row.Id).Update("value", value).Error; err != nil {
				return err
			}
		}
	}
	if len(missing) > 0 {
		return tx.Create(&missing).Error
	}
	return nil
}

func (s *SettingService) GetDefaultXrayConfig() (any, error) {
	var jsonData any
	err := json.Unmarshal([]byte(xrayTemplateConfig), &jsonData)
	if err != nil {
		return nil, err
	}
	return jsonData, nil
}

func extractHostname(host string) string {
	h, _, err := net.SplitHostPort(host)
	// Err is not nil means host does not contain port
	if err != nil {
		h = host
	}

	ip := net.ParseIP(h)
	// If it's not an IP, return as is
	if ip == nil {
		return h
	}

	// If it's an IPv4, return as is
	if ip.To4() != nil {
		return h
	}

	// IPv6 needs bracketing
	return "[" + h + "]"
}

var clientDefaultInts = []string{"expireDiff", "trafficDiff", "pageSize"}
var clientDefaultBools = []string{"tgBotEnable", "subEnable", "subJsonEnable", "subClashEnable", "geofileAutoUpdate"}
var clientDefaultStrings = []string{"subTitle", "subURI", "subJsonURI", "subClashURI", "remarkModel", "datepicker"}
var subscriptionAddressKeys = []string{"subPort", "subPath", "subJsonPath", "subClashPath", "subDomain", "subKeyFile", "subCertFile"}

// GetDefaultSettings returns the shared UI settings, with inbound-authoring
// certificate paths available only to callers granted full panel settings.
func (s *SettingService) GetDefaultSettings(host string, full bool) (map[string]any, error) {
	keys := make([]string, 0, len(clientDefaultInts)+len(clientDefaultBools)+len(clientDefaultStrings)+len(subscriptionAddressKeys)+2)
	keys = append(keys, clientDefaultInts...)
	keys = append(keys, clientDefaultBools...)
	keys = append(keys, clientDefaultStrings...)
	keys = append(keys, subscriptionAddressKeys...)
	if full {
		keys = append(keys, "webCertFile", "webKeyFile")
	}
	rows, err := readSettings(database.GetDB(), keys)
	if err != nil {
		return nil, err
	}
	value := func(key string) string {
		if row, exists := rows[key]; exists {
			return row.Value
		}
		return defaultValueMap[key]
	}
	result := make(map[string]any, len(keys))
	for _, key := range clientDefaultInts {
		n, err := strconv.Atoi(value(key))
		if err != nil {
			return nil, err
		}
		result[key] = n
	}
	for _, key := range clientDefaultBools {
		flag, err := strconv.ParseBool(value(key))
		if err != nil {
			return nil, err
		}
		result[key] = flag
	}
	for _, key := range clientDefaultStrings {
		result[key] = value(key)
	}
	if full {
		result["defaultCert"] = value("webCertFile")
		result["defaultKey"] = value("webKeyFile")
		result["sslCertificates"] = sslCertificateChoices()
	}
	result["ipLimitEnable"], _ = s.GetIpLimitEnable()
	result["xrayAccessLogEnable"] = xray.AccessLogEnabled()
	var core CoreService
	provisioned := core.IsProvisioned()
	result["provisioned"] = provisioned
	result["missingProtocols"] = core.missingProtocols(provisioned)

	subEnable, subJsonEnable, subClashEnable := result["subEnable"].(bool), result["subJsonEnable"].(bool), result["subClashEnable"].(bool)
	if (subEnable && result["subURI"].(string) == "") || (subJsonEnable && result["subJsonURI"].(string) == "") || (subClashEnable && result["subClashURI"].(string) == "") {
		subURI := ""
		subPort, _ := strconv.Atoi(value("subPort"))
		subDomain := value("subDomain")
		subKeyFile, subCertFile := value("subKeyFile"), value("subCertFile")
		subTLS := false
		if subKeyFile != "" && subCertFile != "" {
			subTLS = true
		}
		if subDomain == "" {
			subDomain = extractHostname(host)
		}
		if subTLS {
			subURI = "https://"
		} else {
			subURI = "http://"
		}
		if (subPort == 443 && subTLS) || (subPort == 80 && !subTLS) {
			subURI += subDomain
		} else {
			subURI += fmt.Sprintf("%s:%d", subDomain, subPort)
		}
		if subEnable && result["subURI"].(string) == "" {
			result["subURI"] = subURI + value("subPath")
		}
		if subJsonEnable && result["subJsonURI"].(string) == "" {
			result["subJsonURI"] = subURI + value("subJsonPath")
		}
		if subClashEnable && result["subClashURI"].(string) == "" {
			result["subClashURI"] = subURI + value("subClashPath")
		}
	}

	return result, nil
}
