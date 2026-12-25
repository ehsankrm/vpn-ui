package main

import (
	"fmt"
	"os"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

// This helper is copied into the pinned v1.1.3 checkout and run there. Keeping
// it under .ci in the current repository prevents it from being part of the
// current module's normal go test ./... package walk.
func main() {
	if len(os.Args) != 2 {
		panic("usage: create-v113-fixture <database-path>")
	}
	dbPath := os.Args[1]
	if err := database.InitDB(dbPath); err != nil {
		panic(fmt.Errorf("initialize v1.1.3 database: %w", err))
	}
	db := database.GetDB()
	fail := func(err error) {
		_ = database.CloseDB()
		panic(err)
	}
	var owner model.User
	if err := db.Where("is_super_admin = ?", true).First(&owner).Error; err != nil {
		fail(fmt.Errorf("find v1.1.3 panel owner: %w", err))
	}
	reseller := model.User{
		Username: "v113-stage-reseller",
		Password: "fixture-password-hash",
		Enable: true,
		IsReseller: true,
	}
	if err := db.Create(&reseller).Error; err != nil {
		fail(fmt.Errorf("create v1.1.3 reseller: %w", err))
	}
	inbound := model.Inbound{
		UserId: reseller.Id,
		Tag: "v113-stage-inbound",
		Remark: "v1.1.3 Stage G migration fixture",
		Port: 12000,
		Protocol: model.VLESS,
		Enable: true,
		Settings: `{"clients":[]}`,
		StreamSettings: "{}",
	}
	if err := db.Create(&inbound).Error; err != nil {
		fail(fmt.Errorf("create v1.1.3 inbound: %w", err))
	}
	const groupID = 9001
	if err := db.Create(&model.ClientGroup{ID: groupID, Name: "v113-canonical-group"}).Error; err != nil {
		fail(fmt.Errorf("create v1.1.3 canonical group: %w", err))
	}
	if err := db.Create(&model.GroupInbound{GroupID: groupID, InboundID: inbound.Id}).Error; err != nil {
		fail(fmt.Errorf("map v1.1.3 inbound to canonical group: %w", err))
	}
	account := model.Account{
		OwnerAdminID: reseller.Id,
		OwnerConfirmed: true,
		Email: "v113-stage-client@example.invalid",
		UUID: "v113-stage-client-uuid",
		TotalGB: 10 << 30,
		Enable: true,
	}
	if err := db.Create(&account).Error; err != nil {
		fail(fmt.Errorf("create v1.1.3 account: %w", err))
	}
	if err := db.Create(&model.AccountInbound{AccountId: account.Id, InboundId: inbound.Id}).Error; err != nil {
		fail(fmt.Errorf("create v1.1.3 account membership: %w", err))
	}
	if err := db.Create(&model.AccountGroup{AccountID: account.Id, GroupID: groupID}).Error; err != nil {
		fail(fmt.Errorf("create v1.1.3 authoritative account group membership: %w", err))
	}
	const allowance = int64(20 << 30)
	const charged = int64(10 << 30)
	const consumed = int64(1 << 30)
	profile := model.ResellerProfile{
		UserId: reseller.Id,
		CreatedBy: owner.Id,
		AllowanceBytes: allowance,
		SpentBytes: charged,
	}
	if err := db.Create(&profile).Error; err != nil {
		fail(fmt.Errorf("create v1.1.3 reseller profile: %w", err))
	}
	client := model.ResellerClient{
		Email: account.Email,
		InboundId: inbound.Id,
		UserId: reseller.Id,
		ChargedBytes: charged,
		AllTimeBase: 0,
	}
	if err := db.Create(&client).Error; err != nil {
		fail(fmt.Errorf("create v1.1.3 reseller client: %w", err))
	}
	traffic := xray.ClientTraffic{InboundId: inbound.Id, Email: account.Email, AllTime: consumed}
	if err := db.Create(&traffic).Error; err != nil {
		fail(fmt.Errorf("create v1.1.3 client traffic: %w", err))
	}
	if err := database.Checkpoint(); err != nil {
		fail(fmt.Errorf("checkpoint v1.1.3 database: %w", err))
	}
	if err := database.CloseDB(); err != nil {
		panic(fmt.Errorf("close v1.1.3 database: %w", err))
	}
}
