package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/crypto"
	"github.com/mhsanaei/3x-ui/v2/web/entity"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"gorm.io/gorm"
)

func registerSubResellerRoutes(w *gin.RouterGroup) {
	// Super Admin or delegated parent reseller (strict branch isolation & non-escalation inside handler).
	w.POST("/resellers/:ownerId/policy", requireWalletViewer(), configureResellerPolicyHandler)

	// Viewer routes with strict parent/branch isolation inside handlers.
	v := w.Group("/sub-resellers", requireWalletViewer())
	v.GET("/settings", getSubResellerSettingsHandler)
	v.POST("/settings", requireWalletSuperAdmin(), setSubResellerSettingsHandler)
	v.GET("", listSubResellersHandler)
	v.POST("", createSubResellerHandler)
	v.POST("/:childId/transfer", transferSubResellerCreditHandler)
	v.POST("/:childId/trusted-device", setSubResellerTrustedDeviceHandler)
	v.POST("/:childId/two-factor-required", setSubResellerTwoFactorRequiredHandler)
	v.POST("/:childId/telegram", setSubResellerTelegramHandler)
	v.POST("/:childId/username", setSubResellerUsernameHandler)
	v.POST("/:childId/trash", trashSubResellerHandler)
	v.GET("/transfer-targets", func(c *gin.Context) { (&ResellerController{}).transferTargets(c) })
	v.GET("/trash", listTrashedSubResellersHandler)
	v.POST("/trash/:trashId/restore", restoreSubResellerHandler)
	v.POST("/trash/:trashId/delete", deleteTrashedSubResellerHandler)
	v.POST("/trash/empty", emptyTrashedSubResellersHandler)
	v.GET("/audit", listSubResellerAuditHandler)
}

type resellerPolicyForm struct {
	CanCreateResellers bool  `json:"canCreateResellers" form:"canCreateResellers"`
	MaxSubResellers    int   `json:"maxSubResellers" form:"maxSubResellers"`
	MaxResellerDepth   int   `json:"maxResellerDepth" form:"maxResellerDepth"`
	MaxClients         *int  `json:"maxClients" form:"maxClients"`
	MaxDownloadKbps    int64 `json:"maxDownloadKbps" form:"maxDownloadKbps"`
	MaxUploadKbps      int64 `json:"maxUploadKbps" form:"maxUploadKbps"`
	AllowedGroupIDs     []int   `json:"allowedGroupIds" form:"allowedGroupIds"`
	AllowTrustedDevice  *bool   `json:"allowTrustedDevice" form:"allowTrustedDevice"`
	TelegramAllowed     *bool   `json:"telegramAllowed" form:"telegramAllowed"`
	AllowActivity         *bool   `json:"allowActivity" form:"allowActivity"`
	AllowResellerActivity *bool   `json:"allowResellerActivity" form:"allowResellerActivity"`
	AllowClientActivity   *bool   `json:"allowClientActivity" form:"allowClientActivity"`
	AllowResellerMenu     *bool   `json:"allowResellerMenu" form:"allowResellerMenu"`
	AllowOverview         *bool   `json:"allowOverview" form:"allowOverview"`
	Nickname              *string `json:"nickname" form:"nickname"`
	NewPassword           *string `json:"newPassword" form:"newPassword"`
}

func configureResellerPolicyHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	ownerID, err := strconv.Atoi(c.Param("ownerId"))
	if err != nil || ownerID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var f resellerPolicyForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	caller := session.GetLoginUser(c)
	if !isWalletSuperAdmin(caller) {
		var callerWallet model.OwnerWallet
		if qErr := db.Where("owner_user_id = ?", caller.Id).First(&callerWallet).Error; qErr != nil || (!callerWallet.CanCreateResellers && !caller.AllowResellerMenu) {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
			return
		}
		var childWallet model.OwnerWallet
		if qErr := db.Select("parent_user_id").Where("owner_user_id = ?", ownerID).First(&childWallet).Error; qErr != nil || childWallet.ParentUserID != caller.Id {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
			return
		}
		if f.CanCreateResellers && !callerWallet.CanCreateResellers {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "Sub-reseller creation is not enabled for your account"})
			return
		}
		if callerWallet.MaxSubResellers > 0 && (f.MaxSubResellers == 0 || f.MaxSubResellers > callerWallet.MaxSubResellers) {
			f.MaxSubResellers = callerWallet.MaxSubResellers
		}
		if callerWallet.MaxResellerDepth > 0 && (f.MaxResellerDepth == 0 || f.MaxResellerDepth > callerWallet.MaxResellerDepth) {
			f.MaxResellerDepth = callerWallet.MaxResellerDepth
		}
		if f.MaxClients != nil && callerWallet.MaxClients > 0 && (*f.MaxClients == 0 || *f.MaxClients > callerWallet.MaxClients) {
			mc := callerWallet.MaxClients
			f.MaxClients = &mc
		}
		if callerWallet.MaxDownloadKbps > 0 && (f.MaxDownloadKbps == 0 || f.MaxDownloadKbps > callerWallet.MaxDownloadKbps) {
			f.MaxDownloadKbps = callerWallet.MaxDownloadKbps
		}
		if callerWallet.MaxUploadKbps > 0 && (f.MaxUploadKbps == 0 || f.MaxUploadKbps > callerWallet.MaxUploadKbps) {
			f.MaxUploadKbps = callerWallet.MaxUploadKbps
		}
		if f.AllowTrustedDevice != nil && *f.AllowTrustedDevice && !caller.AllowTrustedDevice {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "Trusted device access is not enabled for your account"})
			return
		}
		if raw := strings.TrimSpace(callerWallet.AllowedGroupIDsJSON); raw != "" && raw != "[]" {
			var allowed []int
			if json.Unmarshal([]byte(raw), &allowed) == nil && len(allowed) > 0 {
				allowedSet := map[int]bool{}
				for _, gid := range allowed {
					allowedSet[gid] = true
				}
				filtered := make([]int, 0, len(f.AllowedGroupIDs))
				for _, gid := range f.AllowedGroupIDs {
					if allowedSet[gid] {
						filtered = append(filtered, gid)
					}
				}
				f.AllowedGroupIDs = filtered
			}
		}
	}
	w, err := database.ConfigureResellerPolicy(db, database.ResellerPolicyInput{
		OwnerUserID:        ownerID,
		CanCreateResellers: f.CanCreateResellers,
		MaxSubResellers:    f.MaxSubResellers,
		MaxResellerDepth:   f.MaxResellerDepth,
		MaxClients:         f.MaxClients,
		MaxDownloadKbps:    f.MaxDownloadKbps,
		MaxUploadKbps:      f.MaxUploadKbps,
		AllowedGroupIDs:    f.AllowedGroupIDs,
		AllowTrustedDevice: f.AllowTrustedDevice,
		ActorUserID:        caller.Id,
	})
	if err == nil && f.TelegramAllowed != nil {
		err = applySubResellerTelegram(db, caller, ownerID, *f.TelegramAllowed)
	}
	if err == nil && f.AllowActivity != nil {
		if !isWalletSuperAdmin(caller) && *f.AllowActivity && !caller.AllowActivity {
			err = errors.New("Activity access is not enabled for your account")
		} else {
			err = db.Model(&model.User{}).Where("id = ?", ownerID).Update("allow_activity", *f.AllowActivity).Error
		}
	}
	if err == nil && f.AllowResellerActivity != nil {
		if !isWalletSuperAdmin(caller) && *f.AllowResellerActivity && !caller.AllowResellerActivity {
			err = errors.New("Reseller activity access is not enabled for your account")
		} else {
			err = db.Model(&model.User{}).Where("id = ?", ownerID).Update("allow_reseller_activity", *f.AllowResellerActivity).Error
		}
	}
	if err == nil && f.AllowClientActivity != nil {
		if !isWalletSuperAdmin(caller) && *f.AllowClientActivity && !caller.AllowClientActivity {
			err = errors.New("Client activity access is not enabled for your account")
		} else {
			err = db.Model(&model.User{}).Where("id = ?", ownerID).Update("allow_client_activity", *f.AllowClientActivity).Error
		}
	}
	if err == nil && f.AllowResellerMenu != nil {
		if !isWalletSuperAdmin(caller) && *f.AllowResellerMenu && !caller.AllowResellerMenu {
			err = errors.New("Resellers & Sub-Resellers menu access is not enabled for your account")
		} else {
			err = db.Model(&model.User{}).Where("id = ?", ownerID).Update("allow_reseller_menu", *f.AllowResellerMenu).Error
		}
	}
	if err == nil && f.AllowOverview != nil {
		if !isWalletSuperAdmin(caller) && *f.AllowOverview && !overviewAccess(caller) {
			err = errors.New("Overview access is not enabled for your account")
		} else {
			var rp model.ResellerProfile
			if rpErr := db.Where("user_id = ?", ownerID).First(&rp).Error; rpErr == nil {
				updates := map[string]any{"allow_overview": *f.AllowOverview}
				if !*f.AllowOverview {
					updates["allow_overview_manage"] = false
				}
				err = db.Model(&model.ResellerProfile{}).Where("id = ?", rp.Id).Updates(updates).Error
			} else if errors.Is(rpErr, gorm.ErrRecordNotFound) {
				err = db.Create(&model.ResellerProfile{
					UserId:        ownerID,
					Unlimited:     true,
					AllowOverview: *f.AllowOverview,
				}).Error
			} else {
				err = rpErr
			}
		}
	}
	if err == nil && f.Nickname != nil {
		err = db.Model(&model.User{}).Where("id = ?", ownerID).Update("nickname", strings.TrimSpace(*f.Nickname)).Error
	}
	if err == nil && f.NewPassword != nil && strings.TrimSpace(*f.NewPassword) != "" {
		pw := *f.NewPassword
		if len(pw) < 4 {
			jsonObj(c, nil, errors.New("رمز عبور باید حداقل ۴ کاراکتر باشد (Password must be at least 4 characters)"))
			return
		}
		if !isWalletSuperAdmin(caller) {
			var childWallet model.OwnerWallet
			if qErr := db.Select("parent_user_id").Where("owner_user_id = ?", ownerID).First(&childWallet).Error; qErr != nil || childWallet.ParentUserID != caller.Id {
				c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
				return
			}
		}
		pwHash, hErr := crypto.HashPasswordAsBcrypt(pw)
		if hErr != nil {
			jsonObj(c, nil, hErr)
			return
		}
		err = db.Model(&model.User{}).Where("id = ?", ownerID).Updates(map[string]any{
			"password":          pwHash,
			"session_version":   gorm.Expr("COALESCE(session_version, 0) + 1"),
			"two_factor_enable": false,
			"two_factor_token":  "",
		}).Error
	}
	jsonObj(c, w, err)
}

func loadUsernamesMap(db *gorm.DB) map[int]string {
	out := map[int]string{}
	var users []model.User
	if err := db.Select("id, username").Find(&users).Error; err == nil {
		for _, u := range users {
			out[u.Id] = u.Username
		}
	}
	return out
}

func loadPanelOwnerIDs(db *gorm.DB) map[int]bool {
	ownerIDs := map[int]bool{}
	var admins []model.User
	if err := db.Select("id").Where("is_super_admin = ? OR is_panel_owner = ?", true, true).Find(&admins).Error; err == nil {
		for _, u := range admins {
			ownerIDs[u.Id] = true
		}
	}
	return ownerIDs
}

func listSubResellersHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	var mainOwnerID int
	if err := db.Model(&model.User{}).Where("is_panel_owner = ?", true).Select("id").Limit(1).Scan(&mainOwnerID).Error; err == nil && mainOwnerID > 0 {
		_ = db.Exec("UPDATE owner_wallets SET parent_user_id = ? WHERE parent_user_id > 0 AND parent_user_id NOT IN (SELECT id FROM users)", mainOwnerID).Error
	}
	var rows []model.OwnerWallet
	q := db.Model(&model.OwnerWallet{}).Order("id ASC")
	if !isWalletSuperAdmin(caller) {
		q = q.Where("parent_user_id = ?", caller.Id)
	}
	if err := q.Find(&rows).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	names := loadUsernamesMap(db)
	ownerIDs := loadPanelOwnerIDs(db)
	trustedMap := map[int]bool{}
	twoFactorReqMap := map[int]bool{}
	twoFactorEnableMap := map[int]bool{}
	activityMap := map[int]bool{}
	resellerActivityMap := map[int]bool{}
	clientActivityMap := map[int]bool{}
	resellerMenuMap := map[int]bool{}
	nicknameMap := map[int]string{}
	if db.Migrator().HasTable(&model.User{}) {
		var tUsers []model.User
		if err := db.Select("id, nickname, allow_trusted_device, allow_activity, allow_reseller_activity, allow_client_activity, allow_reseller_menu, two_factor_required, two_factor_enable").Find(&tUsers).Error; err == nil {
			for _, u := range tUsers {
				trustedMap[u.Id] = u.AllowTrustedDevice
				activityMap[u.Id] = u.AllowActivity
				resellerActivityMap[u.Id] = u.AllowResellerActivity
				clientActivityMap[u.Id] = u.AllowClientActivity
				resellerMenuMap[u.Id] = u.AllowResellerMenu
				twoFactorReqMap[u.Id] = u.TwoFactorRequired
				twoFactorEnableMap[u.Id] = u.TwoFactorEnable
				nicknameMap[u.Id] = u.Nickname
			}
		}
	}
	telegramMap := map[int]bool{}
	if db.Migrator().HasTable(&model.TelegramManager{}) {
		var tMgrs []model.TelegramManager
		if err := db.Select("user_id, features").Find(&tMgrs).Error; err == nil {
			for _, m := range tMgrs {
				telegramMap[m.UserID] = (m.Features & service.TelegramFeatureLink) != 0
			}
		}
	}
	overviewMap := map[int]bool{}
	if db.Migrator().HasTable(&model.ResellerProfile{}) {
		var rps []model.ResellerProfile
		if err := db.Select("user_id, allow_overview").Find(&rps).Error; err == nil {
			for _, rp := range rps {
				overviewMap[rp.UserId] = rp.AllowOverview
			}
		}
	}
	type subResellerRow struct {
		model.OwnerWallet
		OwnerUsername         string `json:"ownerUsername"`
		OwnerNickname         string `json:"ownerNickname"`
		ParentUsername        string `json:"parentUsername"`
		AllowedGroupIDs       []int  `json:"allowedGroupIds"`
		AllowTrustedDevice    bool   `json:"allowTrustedDevice"`
		AllowActivity         bool   `json:"allowActivity"`
		AllowResellerActivity bool   `json:"allowResellerActivity"`
		AllowClientActivity   bool   `json:"allowClientActivity"`
		AllowResellerMenu     bool   `json:"allowResellerMenu"`
		AllowOverview         bool   `json:"allowOverview"`
		TwoFactorRequired     bool   `json:"twoFactorRequired"`
		TwoFactorEnable       bool   `json:"twoFactorEnable"`
		TelegramAllowed       bool   `json:"telegramAllowed"`
	}
	trashedIDs := map[int]bool{}
	if db.Migrator().HasTable(&model.PanelTrash{}) {
		var trashedNames []string
		if err := db.Model(&model.PanelTrash{}).Where("kind = ?", model.TrashKindSubReseller).Pluck("name", &trashedNames).Error; err == nil {
			for _, name := range trashedNames {
				if strings.HasPrefix(name, "sub-reseller-") {
					if tid, pErr := strconv.Atoi(strings.TrimPrefix(name, "sub-reseller-")); pErr == nil && tid > 0 {
						trashedIDs[tid] = true
					}
				}
			}
		}
	}
	out := make([]subResellerRow, 0, len(rows))
	for _, r := range rows {
		if ownerIDs[r.OwnerUserID] || strings.TrimSpace(names[r.OwnerUserID]) == "" || trashedIDs[r.OwnerUserID] {
			continue
		}
		var gids []int
		if raw := strings.TrimSpace(r.AllowedGroupIDsJSON); raw != "" && raw != "[]" {
			_ = json.Unmarshal([]byte(raw), &gids)
		}
		if gids == nil {
			gids = []int{}
		}
		out = append(out, subResellerRow{
			OwnerWallet:           r,
			OwnerUsername:         names[r.OwnerUserID],
			OwnerNickname:         nicknameMap[r.OwnerUserID],
			ParentUsername:        names[r.ParentUserID],
			AllowedGroupIDs:       gids,
			AllowTrustedDevice:    trustedMap[r.OwnerUserID],
			AllowActivity:         activityMap[r.OwnerUserID],
			AllowResellerActivity: resellerActivityMap[r.OwnerUserID],
			AllowClientActivity:   clientActivityMap[r.OwnerUserID],
			AllowResellerMenu:     resellerMenuMap[r.OwnerUserID],
			AllowOverview:         overviewMap[r.OwnerUserID],
			TwoFactorRequired:     twoFactorReqMap[r.OwnerUserID],
			TwoFactorEnable:       twoFactorEnableMap[r.OwnerUserID],
			TelegramAllowed:       telegramMap[r.OwnerUserID],
		})
	}
	jsonObj(c, out, nil)
}

type createSubResellerForm struct {
	ChildUserID           int    `json:"childUserId" form:"childUserId"`
	NewUsername           string `json:"newUsername" form:"newUsername"`
	NewPassword           string `json:"newPassword" form:"newPassword"`
	NewNickname           string `json:"newNickname" form:"newNickname"`
	AllowedGroupIDs       []int  `json:"allowedGroupIds" form:"allowedGroupIds"`
	MaxDownloadKbps       int64  `json:"maxDownloadKbps" form:"maxDownloadKbps"`
	MaxUploadKbps         int64  `json:"maxUploadKbps" form:"maxUploadKbps"`
	MaxClients            int    `json:"maxClients" form:"maxClients"`
	CanCreateResellers    bool   `json:"canCreateResellers" form:"canCreateResellers"`
	AllowTrustedDevice    bool   `json:"allowTrustedDevice" form:"allowTrustedDevice"`
	TelegramAllowed       *bool  `json:"telegramAllowed" form:"telegramAllowed"`
	AllowActivity         *bool  `json:"allowActivity" form:"allowActivity"`
	AllowResellerActivity *bool  `json:"allowResellerActivity" form:"allowResellerActivity"`
	AllowClientActivity   *bool  `json:"allowClientActivity" form:"allowClientActivity"`
	AllowResellerMenu     *bool  `json:"allowResellerMenu" form:"allowResellerMenu"`
	AllowOverview         *bool  `json:"allowOverview" form:"allowOverview"`
	ParentUserID          int    `json:"parentUserId" form:"parentUserId"`
}

func isSubResellerFeatureEnabled(db *gorm.DB) bool {
	if db == nil {
		return false
	}
	var s model.Setting
	if err := db.Where("key = ?", "subResellerEnabled").First(&s).Error; err != nil {
		return false // OFF by default
	}
	v := strings.ToLower(strings.TrimSpace(s.Value))
	return v == "true" || v == "1" || v == "yes"
}

func getSubResellerSettingsHandler(c *gin.Context) {
	jsonObj(c, gin.H{"enabled": isSubResellerFeatureEnabled(database.GetDB())}, nil)
}

func setSubResellerSettingsHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	var req struct {
		Enabled bool `json:"enabled" form:"enabled"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	val := "false"
	if req.Enabled {
		val = "true"
	}
	var s model.Setting
	var err error
	if findErr := db.Where("key = ?", "subResellerEnabled").First(&s).Error; findErr == nil {
		err = db.Model(&model.Setting{}).Where("id = ?", s.Id).Update("value", val).Error
	} else {
		err = db.Create(&model.Setting{Key: "subResellerEnabled", Value: val}).Error
	}
	jsonObj(c, gin.H{"enabled": req.Enabled}, err)
}

func createSubResellerHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	if !isSubResellerFeatureEnabled(db) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "ساخت زیرنماینده در تنظیمات پنل غیرفعال است (Sub-reseller creation is disabled in settings)"})
		return
	}
	var f createSubResellerForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	caller := session.GetLoginUser(c)
	parentID := caller.Id
	if f.ParentUserID > 0 && f.ParentUserID != caller.Id {
		if isWalletSuperAdmin(caller) {
			parentID = f.ParentUserID
		} else {
			cur := f.ParentUserID
			allowed := false
			for depth := 0; depth < 32 && cur > 0; depth++ {
				var w model.OwnerWallet
				if qErr := db.Select("parent_user_id").Where("owner_user_id = ?", cur).First(&w).Error; qErr != nil {
					break
				}
				if w.ParentUserID == caller.Id {
					allowed = true
					break
				}
				cur = w.ParentUserID
			}
			if !allowed {
				c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "زیرنمایندهٔ انتخاب‌شده متعلق به شاخهٔ شما نیست (Selected parent reseller is outside your branch)"})
				return
			}
			parentID = f.ParentUserID
		}
	}
	createdUserID := 0
	if f.ChildUserID <= 0 && strings.TrimSpace(f.NewUsername) != "" {
		newUsername := strings.TrimSpace(f.NewUsername)
		if len(f.NewPassword) < 4 {
			jsonObj(c, nil, errors.New("رمز عبور باید حداقل ۴ کاراکتر باشد (Password must be at least 4 characters)"))
			return
		}
		var dupCount int64
		if err := db.Model(&model.User{}).Where("LOWER(username) = LOWER(?)", newUsername).Count(&dupCount).Error; err != nil {
			jsonObj(c, nil, err)
			return
		}
		if dupCount > 0 {
			jsonObj(c, nil, errors.New("تو سرور همچین اسمی وجود داره (This username already exists on the server)"))
			return
		}
		if db.Migrator().HasTable(&model.PanelTrash{}) {
			var trashedCount int64
			if err := db.Model(&model.PanelTrash{}).
				Where("kind = ? AND LOWER(TRIM(name)) = LOWER(TRIM(?))", service.TrashManager, newUsername).
				Count(&trashedCount).Error; err != nil {
				jsonObj(c, nil, err)
				return
			}
			if trashedCount > 0 {
				jsonObj(c, nil, errors.New("این نام کاربری از قبل در سطل زباله وجود دارد (This username already exists in the recycle bin)"))
				return
			}
		}
		pwHash, err := crypto.HashPasswordAsBcrypt(f.NewPassword)
		if err != nil {
			jsonObj(c, nil, err)
			return
		}
		newUser := model.User{
			Username:     newUsername,
			Password:     pwHash,
			Nickname:     strings.TrimSpace(f.NewNickname),
			Enable:       true,
			IsReseller:   true,
			IsSuperAdmin: false,
		}
		if err := db.Create(&newUser).Error; err != nil {
			jsonObj(c, nil, err)
			return
		}
		_ = db.Create(&model.ResellerProfile{
			UserId:    newUser.Id,
			Unlimited: true,
		}).Error
		f.ChildUserID = newUser.Id
		createdUserID = newUser.Id
	}
	child, err := database.CreateSubReseller(db, database.CreateSubResellerInput{
		ParentUserID:       parentID,
		ChildUserID:        f.ChildUserID,
		AllowedGroupIDs:    f.AllowedGroupIDs,
		MaxDownloadKbps:    f.MaxDownloadKbps,
		MaxUploadKbps:      f.MaxUploadKbps,
		MaxClients:         f.MaxClients,
		CanCreateResellers: f.CanCreateResellers,
		AllowTrustedDevice: f.AllowTrustedDevice,
		ActorUserID:        caller.Id,
		ActorIsOwner:       isWalletSuperAdmin(caller),
	})
	if err != nil {
		if createdUserID > 0 {
			_ = db.Where("user_id = ?", createdUserID).Delete(&model.ResellerProfile{}).Error
			_ = db.Delete(&model.User{}, createdUserID).Error
		}
		if errors.Is(err, database.ErrSubResellerAccessDenied) {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: err.Error()})
			return
		}
	}
	if err == nil && child != nil && f.TelegramAllowed != nil && *f.TelegramAllowed {
		_ = applySubResellerTelegram(db, caller, child.OwnerUserID, true)
	}
	if err == nil && child != nil && f.AllowActivity != nil && *f.AllowActivity {
		if isWalletSuperAdmin(caller) || caller.AllowActivity {
			_ = db.Model(&model.User{}).Where("id = ?", child.OwnerUserID).Update("allow_activity", true).Error
		}
	}
	if err == nil && child != nil && f.AllowResellerActivity != nil && *f.AllowResellerActivity {
		if isWalletSuperAdmin(caller) || caller.AllowResellerActivity {
			_ = db.Model(&model.User{}).Where("id = ?", child.OwnerUserID).Update("allow_reseller_activity", true).Error
		}
	}
	if err == nil && child != nil && f.AllowClientActivity != nil && *f.AllowClientActivity {
		if isWalletSuperAdmin(caller) || caller.AllowClientActivity {
			_ = db.Model(&model.User{}).Where("id = ?", child.OwnerUserID).Update("allow_client_activity", true).Error
		}
	}
	if err == nil && child != nil && f.AllowResellerMenu != nil && *f.AllowResellerMenu {
		if isWalletSuperAdmin(caller) || caller.AllowResellerMenu {
			_ = db.Model(&model.User{}).Where("id = ?", child.OwnerUserID).Update("allow_reseller_menu", true).Error
		}
	}
	if err == nil && child != nil && f.AllowOverview != nil && *f.AllowOverview {
		if isWalletSuperAdmin(caller) || overviewAccess(caller) {
			res := db.Model(&model.ResellerProfile{}).Where("user_id = ?", child.OwnerUserID).Update("allow_overview", true)
			if res.Error == nil && res.RowsAffected == 0 {
				_ = db.Create(&model.ResellerProfile{UserId: child.OwnerUserID, Unlimited: true, AllowOverview: true}).Error
			}
		}
	}
	jsonObj(c, child, err)
}

func setSubResellerTrustedDeviceHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	childID, err := strconv.Atoi(c.Param("childId"))
	if err != nil || childID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var req struct {
		Allow bool `json:"allow" form:"allow"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	caller := session.GetLoginUser(c)
	isOwner := isWalletSuperAdmin(caller)
	if !isOwner {
		var childWallet model.OwnerWallet
		if err := db.Select("parent_user_id").Where("owner_user_id = ?", childID).First(&childWallet).Error; err != nil || childWallet.ParentUserID != caller.Id {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
			return
		}
		if req.Allow && !caller.AllowTrustedDevice {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "Trusted Devices is not enabled for your account"})
			return
		}
	}
	if err := db.Model(&model.User{}).Where("id = ?", childID).Update("allow_trusted_device", req.Allow).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, gin.H{"childId": childID, "allowTrustedDevice": req.Allow}, nil)
}

func setSubResellerTwoFactorRequiredHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	childID, err := strconv.Atoi(c.Param("childId"))
	if err != nil || childID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var req struct {
		Required bool `json:"required" form:"required"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	caller := session.GetLoginUser(c)
	if !isWalletSuperAdmin(caller) {
		var childWallet model.OwnerWallet
		if err := db.Select("parent_user_id").Where("owner_user_id = ?", childID).First(&childWallet).Error; err != nil || childWallet.ParentUserID != caller.Id {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
			return
		}
	}
	if err := db.Model(&model.User{}).Where("id = ?", childID).Update("two_factor_required", req.Required).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, gin.H{"childId": childID, "twoFactorRequired": req.Required}, nil)
}

func applySubResellerTelegram(db *gorm.DB, caller *model.User, childID int, allow bool) error {
	isOwner := isWalletSuperAdmin(caller)
	if !isOwner && allow && (service.TelegramManagerFeatures(db, caller)&service.TelegramFeatureLink) == 0 {
		return errors.New("Telegram access is not enabled for your account")
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var profile model.TelegramManager
		if err := tx.FirstOrCreate(&profile, model.TelegramManager{UserID: childID}).Error; err != nil {
			return err
		}
		next := profile.Features
		if allow {
			grant := service.TelegramFeatureLink | service.TelegramFeatureReports
			if !isOwner {
				grant &= service.TelegramManagerFeatures(tx, caller)
			}
			next |= grant
		} else {
			next &^= (service.TelegramFeatureLink | service.TelegramFeatureReports)
		}
		return tx.Model(&profile).UpdateColumn("features", next).Error
	})
}

func setSubResellerTelegramHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	childID, err := strconv.Atoi(c.Param("childId"))
	if err != nil || childID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var req struct {
		Allow bool `json:"allow" form:"allow"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	caller := session.GetLoginUser(c)
	isOwner := isWalletSuperAdmin(caller)
	if !isOwner {
		var childWallet model.OwnerWallet
		if err := db.Select("parent_user_id").Where("owner_user_id = ?", childID).First(&childWallet).Error; err != nil || childWallet.ParentUserID != caller.Id {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
			return
		}
		if req.Allow && (service.TelegramManagerFeatures(db, caller)&service.TelegramFeatureLink) == 0 {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: "Telegram access is not enabled for your account"})
			return
		}
	}
	if err := applySubResellerTelegram(db, caller, childID, req.Allow); err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, gin.H{"childId": childID, "telegramAllowed": req.Allow}, nil)
}

func setSubResellerUsernameHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	childID, err := strconv.Atoi(c.Param("childId"))
	if err != nil || childID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var req struct {
		Username string `json:"username" form:"username"`
	}
	if err := c.ShouldBind(&req); err != nil {
		jsonObj(c, nil, err)
		return
	}
	newName := strings.TrimSpace(req.Username)
	if len(newName) < 2 {
		jsonObj(c, nil, errors.New("نام کاربری باید حداقل ۲ کاراکتر باشد (Username must be at least 2 characters)"))
		return
	}
	caller := session.GetLoginUser(c)
	isOwner := isWalletSuperAdmin(caller)
	if !isOwner {
		var childWallet model.OwnerWallet
		if err := db.Select("parent_user_id").Where("owner_user_id = ?", childID).First(&childWallet).Error; err != nil || childWallet.ParentUserID != caller.Id {
			c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
			return
		}
	}
	var dupCount int64
	if err := db.Model(&model.User{}).Where("LOWER(username) = LOWER(?) AND id != ?", newName, childID).Count(&dupCount).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	if dupCount > 0 {
		jsonObj(c, nil, errors.New("تو سرور همچین اسمی وجود داره (This username already exists on the server)"))
		return
	}
	if err := db.Model(&model.User{}).Where("id = ?", childID).Updates(map[string]any{
		"username":        newName,
		"session_version": gorm.Expr("COALESCE(session_version, 0) + 1"),
	}).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	jsonObj(c, gin.H{"childId": childID, "username": newName}, nil)
}

type transferCreditForm struct {
	ParentUserID       int    `json:"parentUserId" form:"parentUserId"`
	Amount             int64  `json:"amount" form:"amount"`
	DurationDays       int    `json:"durationDays" form:"durationDays"`
	ConfirmCrossParent bool   `json:"confirmCrossParent" form:"confirmCrossParent"`
	IdempotencyKey     string `json:"idempotencyKey" form:"idempotencyKey"`
	Note               string `json:"note" form:"note"`
}

func transferSubResellerCreditHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	childID, err := strconv.Atoi(c.Param("childId"))
	if err != nil || childID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var f transferCreditForm
	if err := c.ShouldBind(&f); err != nil {
		jsonObj(c, nil, err)
		return
	}
	if strings.TrimSpace(f.IdempotencyKey) == "" {
		f.IdempotencyKey = fmt.Sprintf("transfer:%d:%d:%d", childID, f.Amount, time.Now().UnixNano())
	}
	caller := session.GetLoginUser(c)
	parentID := caller.Id
	if f.ParentUserID > 0 && isWalletSuperAdmin(caller) {
		parentID = f.ParentUserID
	}
	err = database.TransferWalletCredit(db, database.TransferWalletCreditInput{
		ParentUserID:       parentID,
		ChildUserID:        childID,
		Amount:             f.Amount,
		DurationDays:       f.DurationDays,
		ActorUserID:        caller.Id,
		ActorIsOwner:       isWalletSuperAdmin(caller),
		ConfirmCrossParent: f.ConfirmCrossParent,
		IdempotencyKey:     f.IdempotencyKey,
		Note:               f.Note,
	})
	if errors.Is(err, database.ErrSubResellerAccessDenied) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
		return
	}
	if errors.Is(err, database.ErrSubResellerCrossParent) {
		names := loadUsernamesMap(db)
		childName := names[childID]
		if childName == "" {
			childName = fmt.Sprintf("#%d", childID)
		}
		var childWallet model.OwnerWallet
		actualParentID := 0
		if qErr := db.Select("parent_user_id").Where("owner_user_id = ?", childID).First(&childWallet).Error; qErr == nil {
			actualParentID = childWallet.ParentUserID
		}
		realParentName := names[actualParentID]
		msg := fmt.Sprintf("این کاربر (%s) زیرمجموعهٔ مستقیم پنل اصلی است و والد دیگری ندارد. آیا انتقال از نمایندهٔ انتخاب‌شده را تأیید می‌کنید؟", childName)
		if actualParentID > 0 {
			if realParentName == "" {
				realParentName = fmt.Sprintf("#%d", actualParentID)
			}
			msg = fmt.Sprintf("این زیرنماینده (%s) متعلق به «%s» است. آیا انتقال اعتبار از نمایندهٔ انتخاب‌شده را تأیید می‌کنید؟", childName, realParentName)
		}
		c.JSON(http.StatusConflict, entity.Msg{
			Success: false,
			Msg:     msg,
			Obj: gin.H{
				"requiresCrossParentConfirm": true,
				"childId":                    childID,
				"childUsername":              childName,
				"actualParentId":             actualParentID,
				"actualParentUsername":       realParentName,
			},
		})
		return
	}
	if errors.Is(err, database.ErrInsufficientWalletFunds) {
		jsonMsg(c, "", errors.New(I18nWeb(c, "pages.wallet.insufficientResellerBalance")))
		return
	}
	jsonMsg(c, "", err)
}

type trashSubResellerForm struct {
	RefundFreeBalance bool   `json:"refundFreeBalance" form:"refundFreeBalance"`
	TransferToUserID  int    `json:"transferToUserId" form:"transferToUserId"`
	IdempotencyKey    string `json:"idempotencyKey" form:"idempotencyKey"`
}

func trashSubResellerHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	childID, err := strconv.Atoi(c.Param("childId"))
	if err != nil || childID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	var f trashSubResellerForm
	_ = c.ShouldBind(&f)
	caller := session.GetLoginUser(c)
	isOwner := isWalletSuperAdmin(caller)
	if isOwner {
		var uCount int64
		if qErr := db.Model(&model.User{}).Where("id = ?", childID).Count(&uCount).Error; qErr == nil && uCount == 0 {
			_ = db.Where("owner_user_id = ?", childID).Delete(&model.OwnerWallet{}).Error
			jsonObj(c, gin.H{"orphanDeleted": true, "childId": childID}, nil)
			return
		}
	}
	trash, err := database.TrashSubReseller(db, database.TrashSubResellerInput{
		ParentUserID:              caller.Id,
		ChildUserID:               childID,
		ActorUserID:               caller.Id,
		ActorIsOwner:              isOwner,
		RefundFreeBalanceToParent: f.RefundFreeBalance,
		TransferToUserID:          f.TransferToUserID,
		IdempotencyKey:            f.IdempotencyKey,
	})
	if errors.Is(err, database.ErrSubResellerAccessDenied) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
		return
	}
	jsonObj(c, trash, err)
}

func listTrashedSubResellersHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	q := db.Model(&model.PanelTrash{}).Where("kind = ?", model.TrashKindSubReseller).Order("id DESC")
	if !isWalletSuperAdmin(caller) {
		q = q.Where("owner_id = ?", caller.Id)
	}
	var rows []model.PanelTrash
	if err := q.Limit(100).Find(&rows).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	names := loadUsernamesMap(db)
	ownerIDs := loadPanelOwnerIDs(db)
	nicknames := map[int]string{}
	if db.Migrator().HasTable(&model.User{}) {
		var uRows []model.User
		if err := db.Select("id, nickname").Find(&uRows).Error; err == nil {
			for _, u := range uRows {
				nicknames[u.Id] = u.Nickname
			}
		}
	}
	type trashSnap struct {
		ChildUserID   int    `json:"childUserId"`
		ChildUsername string `json:"childUsername"`
		ChildNickname string `json:"childNickname"`
		ParentUserID  int    `json:"parentUserId"`
	}
	type trashRow struct {
		model.PanelTrash
		OwnerUserID    int    `json:"ownerUserId"`
		OwnerUsername  string `json:"ownerUsername"`
		OwnerNickname  string `json:"ownerNickname"`
		ParentUsername string `json:"parentUsername"`
	}
	out := make([]trashRow, 0, len(rows))
	for _, r := range rows {
		var snap trashSnap
		_ = json.Unmarshal([]byte(r.Payload), &snap)
		uname := strings.TrimSpace(names[snap.ChildUserID])
		if uname == "" {
			uname = strings.TrimSpace(snap.ChildUsername)
		}
		if uname == "" {
			uname = r.Name
		}
		nick := strings.TrimSpace(nicknames[snap.ChildUserID])
		if nick == "" {
			nick = strings.TrimSpace(snap.ChildNickname)
		}
		pname := strings.TrimSpace(names[snap.ParentUserID])
		if ownerIDs[snap.ParentUserID] {
			pname = "Panel owner"
		}
		if pname == "" && r.OwnerID > 0 {
			pname = strings.TrimSpace(names[r.OwnerID])
			if ownerIDs[r.OwnerID] {
				pname = "Panel owner"
			}
		}
		out = append(out, trashRow{
			PanelTrash:     r,
			OwnerUserID:    snap.ChildUserID,
			OwnerUsername:  uname,
			OwnerNickname:  nick,
			ParentUsername: pname,
		})
	}
	jsonObj(c, out, nil)
}

func restoreSubResellerHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	trashID, err := strconv.ParseInt(c.Param("trashId"), 10, 64)
	if err != nil || trashID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	caller := session.GetLoginUser(c)
	w, err := database.RestoreSubResellerFromTrash(db, trashID, caller.Id, isWalletSuperAdmin(caller), time.Now().UTC())
	if errors.Is(err, database.ErrSubResellerAccessDenied) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
		return
	}
	jsonObj(c, w, err)
}

func deleteTrashedSubResellerHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	trashID, err := strconv.ParseInt(c.Param("trashId"), 10, 64)
	if err != nil || trashID <= 0 {
		jsonObj(c, nil, database.ErrWalletInvalidInput)
		return
	}
	caller := session.GetLoginUser(c)
	err = database.PurgeSubResellerFromTrash(db, trashID, caller.Id, isWalletSuperAdmin(caller), time.Now().UTC())
	if errors.Is(err, database.ErrSubResellerAccessDenied) {
		c.JSON(http.StatusForbidden, entity.Msg{Success: false, Msg: I18nWeb(c, "pages.admins.ownerOnly")})
		return
	}
	jsonMsg(c, "", err)
}

func emptyTrashedSubResellersHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	isOwner := isWalletSuperAdmin(caller)
	q := db.Model(&model.PanelTrash{}).Where("kind = ?", model.TrashKindSubReseller)
	if !isOwner {
		q = q.Where("owner_id = ?", caller.Id)
	}
	var rows []model.PanelTrash
	if err := q.Find(&rows).Error; err != nil {
		jsonMsg(c, "", err)
		return
	}
	now := time.Now().UTC()
	for _, r := range rows {
		if err := database.PurgeSubResellerFromTrash(db, r.Id, caller.Id, isOwner, now); err != nil {
			jsonMsg(c, "", err)
			return
		}
	}
	jsonMsg(c, "", nil)
}

func listSubResellerAuditHandler(c *gin.Context) {
	db := database.GetDB()
	if db == nil {
		jsonObj(c, nil, errors.New("database unavailable"))
		return
	}
	caller := session.GetLoginUser(c)
	q := db.Model(&model.ResellerAuditEvent{}).Order("id DESC")
	if !isWalletSuperAdmin(caller) {
		q = q.Where("actor_user_id = ? OR parent_user_id = ? OR target_user_id = ?", caller.Id, caller.Id, caller.Id)
	}
	var rows []model.ResellerAuditEvent
	if err := q.Limit(500).Find(&rows).Error; err != nil {
		jsonObj(c, nil, err)
		return
	}
	names := loadUsernamesMap(db)
	ownerIDs := loadPanelOwnerIDs(db)
	type auditRow struct {
		model.ResellerAuditEvent
		ActorUsername  string `json:"actorUsername"`
		ParentUsername string `json:"parentUsername"`
		TargetUsername string `json:"targetUsername"`
	}
	out := make([]auditRow, 0, len(rows))
	for _, r := range rows {
		if ownerIDs[r.TargetUserID] {
			continue
		}
		targetName := strings.TrimSpace(names[r.TargetUserID])
		if targetName == "" {
			continue
		}
		if r.ParentUserID > 0 && !ownerIDs[r.ParentUserID] && strings.TrimSpace(names[r.ParentUserID]) == "" {
			continue
		}
		actorName := strings.TrimSpace(names[r.ActorUserID])
		if actorName == "" {
			actorName = "—"
		}
		parentName := strings.TrimSpace(names[r.ParentUserID])
		if ownerIDs[r.ParentUserID] || parentName == "" {
			parentName = "—"
		}
		out = append(out, auditRow{
			ResellerAuditEvent: r,
			ActorUsername:      actorName,
			ParentUsername:     parentName,
			TargetUsername:     targetName,
		})
	}
	jsonObj(c, out, nil)
}
