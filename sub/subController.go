package sub

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
	"github.com/mhsanaei/3x-ui/v2/web/service"

	"github.com/gin-gonic/gin"
)

// SUBController handles HTTP requests for subscription links and JSON configurations.
type SUBController struct {
	subTitle         string
	subSupportUrl    string
	subProfileUrl    string
	subAnnounce      string
	subEnableRouting bool
	subRoutingRules  string
	subPath          string
	subJsonPath      string
	subClashPath     string
	jsonEnabled      bool
	clashEnabled     bool
	subEncrypt       bool
	updateInterval   string

	subService      *SubService
	subJsonService  *SubJsonService
	subClashService *SubClashService
}

// NewSUBController creates a new subscription controller with the given configuration.
func NewSUBController(
	g *gin.RouterGroup,
	subPath string,
	jsonPath string,
	clashPath string,
	jsonEnabled bool,
	clashEnabled bool,
	encrypt bool,
	showInfo bool,
	update string,
	jsonFragment string,
	jsonNoise string,
	jsonMux string,
	jsonRules string,
	subTitle string,
	subSupportUrl string,
	subProfileUrl string,
	subAnnounce string,
	subEnableRouting bool,
	subRoutingRules string,
) *SUBController {
	sub := NewSubService(showInfo, "")
	a := &SUBController{
		subTitle:         subTitle,
		subSupportUrl:    subSupportUrl,
		subProfileUrl:    subProfileUrl,
		subAnnounce:      subAnnounce,
		subEnableRouting: subEnableRouting,
		subRoutingRules:  subRoutingRules,
		subPath:          subPath,
		subJsonPath:      jsonPath,
		subClashPath:     clashPath,
		jsonEnabled:      jsonEnabled,
		clashEnabled:     clashEnabled,
		subEncrypt:       encrypt,
		updateInterval:   update,

		subService:      sub,
		subJsonService:  NewSubJsonService(jsonFragment, jsonNoise, jsonMux, jsonRules, sub),
		subClashService: NewSubClashService(sub),
	}
	a.initRouter(g)
	return a
}

// initRouter registers HTTP routes for subscription links and JSON endpoints
// on the provided router group.
func (a *SUBController) initRouter(g *gin.RouterGroup) {
	gLink := g.Group(a.subPath)
	gLink.Use(resolvePasarGuardSubscription)
	gLink.GET(":subid", a.subs)
	gLink.GET(":subid/raw", a.subs)
	// Client config downloads offered by the subscriber page (OpenVPN .ovpn, wg-c/awg
	// .conf). Under the raw sub path so it inherits the same host, port and base path,
	// and so the subId stays the only credential involved.
	gLink.GET(":subid/configs/:key", a.subConfig)
	gLink.POST(":subid/self-service/rotate-link", a.subRotateLink)
	gLink.POST(":subid/self-service/tg-alert", a.subTgAlert)
	if a.jsonEnabled {
		gJson := g.Group(a.subJsonPath)
		gJson.Use(resolvePasarGuardSubscription)
		gJson.GET(":subid", a.subJsons)
	}
	if a.clashEnabled {
		gClash := g.Group(a.subClashPath)
		gClash.Use(resolvePasarGuardSubscription)
		gClash.GET(":subid", a.subClashs)
	}
}

// subs handles HTTP requests for subscription links, returning either HTML page or base64-encoded subscription data.
func (a *SUBController) subs(c *gin.Context) {
	subId := c.Param("subid")
	scheme, host, hostWithPort, hostHeader := a.subService.ResolveRequest(c)
	accept := c.GetHeader("Accept")
	pageRequest := !strings.HasSuffix(c.FullPath(), "/raw") && (strings.Contains(strings.ToLower(accept), "text/html") ||
		c.Query("html") == "1" || strings.EqualFold(c.Query("view"), "html"))
	var native []nativeConnection
	var cards *[]nativeConnection
	if pageRequest {
		cards = &native
	}
	subscription := a.subService.forResponse()
	subs, lastOnline, traffic, err := subscription.getSubs(subId, host, pageRequest, "", cards)
	if err != nil {
		c.String(400, "Error!")
	} else {
		tierFilter := c.Query("tier")
		onlineOnly := c.Query("online") == "1"
		lowPing := c.Query("lowping") == "1"
		filteredSubs := FilterSubscriptionLinks(subs, tierFilter, onlineOnly, lowPing)
		result := ""
		for _, sub := range filteredSubs {
			result += sub + "\n"
		}

		// If the request expects HTML (e.g., browser) or explicitly asked (?html=1 or ?view=html), render the info page here
		if pageRequest {
			// Build page data in service
			subURL, subJsonURL, subClashURL := a.subService.BuildURLs(scheme, hostWithPort, a.subPath, a.subJsonPath, a.subClashPath, subId)
			if !a.jsonEnabled {
				subJsonURL = ""
			}
			if !a.clashEnabled {
				subClashURL = ""
			}
			// Get base_path from context (set by middleware)
			basePath, exists := c.Get("base_path")
			if !exists {
				basePath = "/"
			}
			// Add subId to base_path for asset URLs
			basePathStr := basePath.(string)
			if basePathStr == "/" {
				basePathStr = "/" + subId + "/"
			} else {
				// Remove trailing slash if exists, add subId, then add trailing slash
				basePathStr = strings.TrimRight(basePathStr, "/") + "/" + subId + "/"
			}
			page := a.subService.BuildPageData(subId, hostHeader, traffic, lastOnline, filteredSubs, subURL, subJsonURL, subClashURL, basePathStr)
			// Match each download to its inbound and account, including accounts
			// that share a subscription ID.
			profiles := subscription.ConfigLinks(subId, host, scheme, hostWithPort, a.subPath)
			profilesByInbound := make(map[int][]SubConfigLink)
			for _, profile := range profiles {
				profilesByInbound[profile.inboundID] = append(profilesByInbound[profile.inboundID], profile)
			}
			connections := struct {
				Manual, OpenVPN []nativeConnection
				Files, GRE      []SubConfigLink
			}{}
			var wireGuardDownloads, amneziaDownloads []SubConfigLink
			for _, card := range native {
				for _, profile := range profilesByInbound[card.inboundID] {
					if profile.account == card.account {
						card.Downloads = append(card.Downloads, profile)
					}
				}
				switch {
				case card.protocol == model.OPENVPN:
					connections.OpenVPN = append(connections.OpenVPN, card)
				case len(card.Downloads) == 0:
					connections.Manual = append(connections.Manual, card)
				case card.protocol == model.WGC:
					wireGuardDownloads = append(wireGuardDownloads, card.Downloads...)
				case card.protocol == model.AWG:
					amneziaDownloads = append(amneziaDownloads, card.Downloads...)
				case card.protocol == model.GRE:
					// Start a new row so an odd number of preceding files cannot split a GRE pair.
					connections.GRE = append(connections.GRE, card.Downloads...)
				default:
					connections.Files = append(connections.Files, card.Downloads...)
				}
			}
			connections.Files = append(append(wireGuardDownloads, amneziaDownloads...), connections.Files...)
			settings := &service.SettingService{}
			apps, err := settings.SubscriptionApps()
			if err != nil {
				logger.Warning("Could not load subscription apps:", err)
			}
			var androidApps, iosApps, windowsApps, macosApps []service.SubscriptionApp
			for _, app := range apps {
				switch app.Platform {
				case "android":
					androidApps = append(androidApps, app)
				case "ios":
					iosApps = append(iosApps, app)
				case "windows":
					windowsApps = append(windowsApps, app)
				case "macos":
					macosApps = append(macosApps, app)
				}
			}
			portal := BuildSubPortalData(
				subId, host, subURL, a.subSupportUrl, filteredSubs, native,
				traffic.Up+traffic.Down, traffic.Total, traffic.ExpiryTime, lastOnline,
				tierFilter, onlineOnly, lowPing, time.Now(),
			)
			c.Header("Cache-Control", "no-store")
			c.Header("Referrer-Policy", "no-referrer")
			c.HTML(200, "subpage.html", gin.H{
				"brand_name":      (&service.SettingService{}).GetBrandName(),
				"lang":            locale.RequestLanguage(c),
				"title":           "subscription.title",
				"cur_ver":         config.GetVersion(),
				"asset_ver":       config.GetAssetVersion(),
				"host":            page.Host,
				"base_path":       page.BasePath,
				"sId":             page.SId,
				"download":        page.Download,
				"upload":          page.Upload,
				"total":           page.Total,
				"used":            page.Used,
				"remained":        page.Remained,
				"expire":          page.Expire,
				"lastOnline":      page.LastOnline,
				"datepicker":      page.Datepicker,
				"downloadByte":    page.DownloadByte,
				"uploadByte":      page.UploadByte,
				"totalByte":       page.TotalByte,
				"enabled":         page.Enabled,
				"subUrl":          page.SubUrl,
				"subJsonUrl":      page.SubJsonUrl,
				"subClashUrl":     page.SubClashUrl,
				"result":          page.Result,
				"connections":     connections,
				"renewalPlans":    subscription.scope.automaticRenewals(),
				"fairUsePolicies": subscription.scope.fairUsePolicies(),
				"androidApps":     androidApps,
				"iosApps":         iosApps,
				"windowsApps":     windowsApps,
				"macosApps":       macosApps,
				"portal":          portal,
			})
			return
		}

		// Add headers
		header := fmt.Sprintf("upload=%d; download=%d; total=%d; expire=%d", traffic.Up, traffic.Down, traffic.Total, traffic.ExpiryTime/1000)
		profileUrl := a.subProfileUrl
		if profileUrl == "" {
			profileUrl = fmt.Sprintf("%s://%s%s", scheme, hostWithPort, c.Request.RequestURI)
		}
		a.ApplyCommonHeaders(c, header, a.updateInterval, a.subTitle, a.subSupportUrl, profileUrl, a.subAnnounce, a.subEnableRouting, a.subRoutingRules)

		if a.subEncrypt {
			c.String(200, base64.StdEncoding.EncodeToString([]byte(result)))
		} else {
			c.String(200, result)
		}
	}
}

// subConfig serves one client config file (an OpenVPN .ovpn or a WireGuard/AmneziaWG
// .conf) for the account behind the subId. The key names an inbound and variant; anything
// that does not resolve to a config this subscription owns is a flat 404, so the route
// says nothing about inbounds the caller has no subId for.
func (a *SUBController) subConfig(c *gin.Context) {
	subId := c.Param("subid")
	_, host, _, _ := a.subService.ResolveRequest(c)
	cfg, ok := a.subService.ConfigFile(subId, host, c.Param("key"))
	if !ok {
		c.String(404, "Not found")
		return
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", cfg.Filename))
	c.Data(200, cfg.ContentType+"; charset=utf-8", []byte(cfg.Content))
}

// subJsons handles HTTP requests for JSON subscription configurations.
func (a *SUBController) subJsons(c *gin.Context) {
	subId := c.Param("subid")
	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	jsonSub, header, err := a.subJsonService.GetJson(subId, host)
	if err != nil || len(jsonSub) == 0 {
		c.String(400, "Error!")
	} else {
		profileUrl := a.subProfileUrl
		if profileUrl == "" {
			profileUrl = fmt.Sprintf("%s://%s%s", scheme, hostWithPort, c.Request.RequestURI)
		}
		a.ApplyCommonHeaders(c, header, a.updateInterval, a.subTitle, a.subSupportUrl, profileUrl, a.subAnnounce, a.subEnableRouting, a.subRoutingRules)

		c.String(200, jsonSub)
	}
}

func (a *SUBController) subClashs(c *gin.Context) {
	subId := c.Param("subid")
	scheme, host, hostWithPort, _ := a.subService.ResolveRequest(c)
	clashSub, header, err := a.subClashService.GetClash(subId, host)
	if err != nil || len(clashSub) == 0 {
		c.String(400, "Error!")
	} else {
		profileUrl := a.subProfileUrl
		if profileUrl == "" {
			profileUrl = fmt.Sprintf("%s://%s%s", scheme, hostWithPort, c.Request.RequestURI)
		}
		a.ApplyCommonHeaders(c, header, a.updateInterval, a.subTitle, a.subSupportUrl, profileUrl, a.subAnnounce, a.subEnableRouting, a.subRoutingRules)
		c.Data(200, "application/yaml; charset=utf-8", []byte(clashSub))
	}
}

// ApplyCommonHeaders sets common HTTP headers for subscription responses including user info, update interval, and profile title.
func (a *SUBController) ApplyCommonHeaders(
	c *gin.Context,
	header,
	updateInterval,
	profileTitle string,
	profileSupportUrl string,
	profileUrl string,
	profileAnnounce string,
	profileEnableRouting bool,
	profileRoutingRules string,
) {
	c.Writer.Header().Set("Subscription-Userinfo", header)
	c.Writer.Header().Set("Profile-Update-Interval", updateInterval)

	//Basics
	if profileTitle != "" {
		c.Writer.Header().Set("Profile-Title", "base64:"+base64.StdEncoding.EncodeToString([]byte(profileTitle)))
	}
	if profileSupportUrl != "" {
		c.Writer.Header().Set("Support-Url", profileSupportUrl)
	}
	if profileUrl != "" {
		c.Writer.Header().Set("Profile-Web-Page-Url", profileUrl)
	}
	if profileAnnounce != "" {
		c.Writer.Header().Set("Announce", "base64:"+base64.StdEncoding.EncodeToString([]byte(profileAnnounce)))
	}

	//Advanced (Happ)
	c.Writer.Header().Set("Routing-Enable", strconv.FormatBool(profileEnableRouting))
	if profileRoutingRules != "" {
		c.Writer.Header().Set("Routing", profileRoutingRules)
	}
}

// subRotateLink rotates the account's subscription ID behind an explicit confirmation field.
func (a *SUBController) subRotateLink(c *gin.Context) {
	subID := c.Param("subid")
	var req struct {
		Confirm bool `json:"confirm" form:"confirm"`
	}
	_ = c.ShouldBind(&req)
	if !req.Confirm {
		c.JSON(400, gin.H{"success": false, "msg": "confirmation required"})
		return
	}
	newID, err := RotateAccountSubID(subID)
	if err != nil {
		c.JSON(404, gin.H{"success": false, "msg": "subscription not found"})
		return
	}
	scheme, _, hostWithPort, _ := a.subService.ResolveRequest(c)
	newURL, _, _ := a.subService.BuildURLs(scheme, hostWithPort, a.subPath, a.subJsonPath, a.subClashPath, newID)
	c.JSON(200, gin.H{"success": true, "newSubId": newID, "newUrl": newURL})
}

// subTgAlert saves the subscriber's opt-in preference for expiry/quota Telegram alerts.
func (a *SUBController) subTgAlert(c *gin.Context) {
	subID := c.Param("subid")
	var req struct {
		Enabled bool `json:"enabled" form:"enabled"`
	}
	if err := c.ShouldBind(&req); err != nil {
		c.JSON(400, gin.H{"success": false, "msg": "invalid request"})
		return
	}
	if err := RecordSubTgAlert(subID, req.Enabled); err != nil {
		c.JSON(500, gin.H{"success": false, "msg": "could not save preference"})
		return
	}
	c.JSON(200, gin.H{"success": true, "enabled": req.Enabled})
}

