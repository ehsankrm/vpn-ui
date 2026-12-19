package service

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func openRadiusRetirementAdminTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "retire_admin.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.RadiusRetirementIntent{}, &model.RadiusRetirementAuditLog{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestIsSupportedRadiusRetirementProtocol(t *testing.T) {
	for _, proto := range []string{"openconnect", "OpenConnect", "ikev2", " IKEV2 "} {
		if !IsSupportedRadiusRetirementProtocol(proto) {
			t.Fatalf("expected protocol %q to be supported", proto)
		}
	}
	for _, proto := range []string{"", "wireguard", "openvpn", "l2tp", "pptp", "sstp", "amneziawg"} {
		if IsSupportedRadiusRetirementProtocol(proto) {
			t.Fatalf("expected protocol %q to be unsupported", proto)
		}
	}
}

func TestRadiusRetirementAdminDTORedactsSensitiveFieldsAndRawErrors(t *testing.T) {
	db := openRadiusRetirementAdminTestDB(t)
	now := time.Unix(9000, 0)
	intent := model.RadiusRetirementIntent{
		IntentKey:              "admin-dto-1",
		VictimSessionKey:       "secret-session-key-123",
		VictimOwnerVersion:     1,
		VictimIP:               "198.51.100.77",
		Protocol:               "openconnect",
		GroupID:                17,
		NASIdentity:            "secret-nas-host",
		ClientIdentity:         "secret-user@example.com",
		ClaimToken:             "secret-claim-token",
		ClaimedBy:              "secret-worker-id",
		State:                  "quarantined",
		QuarantineReason:       "max_cycle_failures",
		QuarantinedAt:          8950,
		LastError:              "occtl socket /var/run/ocserv/occtl-17.sock failed for 198.51.100.77: ambiguous tunnel session identity",
		FailureCount:           20,
		TunnelTerminationState: "pending",
		TrafficFoldState:       "pending",
		AccountingDetachState:  "pending",
		CreatedAt:              8900,
		UpdatedAt:              8950,
	}
	if err := db.Create(&intent).Error; err != nil {
		t.Fatal(err)
	}

	rows, more, _, err := ListRadiusRetirementAttentionAdmin(db, "quarantined", 0, 10, now)
	if err != nil || more || len(rows) != 1 {
		t.Fatalf("list failed: len=%d more=%v err=%v", len(rows), more, err)
	}
	rawJSON, err := json.Marshal(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	body := string(rawJSON)
	for _, forbidden := range []string{
		"secret-session-key-123",
		"198.51.100.77",
		"secret-nas-host",
		"secret-user@example.com",
		"secret-claim-token",
		"secret-worker-id",
		"/var/run/ocserv",
		"lastError",
	} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("DTO leaked sensitive data %q: %s", forbidden, body)
		}
	}
	if rows[0].ErrorCode != "max_cycle_failures" {
		t.Fatalf("expected controlled errorCode max_cycle_failures, got %q", rows[0].ErrorCode)
	}
}

func TestRequeueQuarantinedRadiusRetirementAdminRejectsUnsupportedWithoutMutation(t *testing.T) {
	db := openRadiusRetirementAdminTestDB(t)
	now := time.Unix(9100, 0)
	unsupported := model.RadiusRetirementIntent{
		IntentKey: "admin-unsup-1", VictimSessionKey: "v-unsup", VictimOwnerVersion: 1,
		VictimIP: "10.10.4.1", Protocol: "wireguard", GroupID: 5, NASIdentity: "nas", ClientIdentity: "c",
		State: "quarantined", QuarantineReason: "unsupported_protocol", QuarantinedAt: 9050,
		FailureCount: 1, CreatedAt: 9000, UpdatedAt: 9050,
	}
	if err := db.Create(&unsupported).Error; err != nil {
		t.Fatal(err)
	}

	err := RequeueQuarantinedRadiusRetirementAdmin(db, unsupported.Id, 1, "owner", "force retry", now)
	if !errors.Is(err, ErrRadiusRetirementRequeueUnsupportedProtocol) {
		t.Fatalf("expected ErrRadiusRetirementRequeueUnsupportedProtocol, got %v", err)
	}

	var after model.RadiusRetirementIntent
	if err := db.First(&after, unsupported.Id).Error; err != nil {
		t.Fatal(err)
	}
	if after.State != "quarantined" || after.RequeueCount != 0 {
		t.Fatalf("unsupported protocol intent mutated: %+v", after)
	}
	var auditCount int64
	if err := db.Model(&model.RadiusRetirementAuditLog{}).Where("intent_id = ?", unsupported.Id).Count(&auditCount).Error; err != nil || auditCount != 0 {
		t.Fatalf("expected 0 audit rows, got %d (err=%v)", auditCount, err)
	}
}
