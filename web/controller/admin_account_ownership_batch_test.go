package controller

import (
	"fmt"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
)

func TestSuperAdminBatchOwnershipEndpointTransfersAllSelectedClients(t *testing.T) {
	env := newBulkMembershipEnv(t)
	db := database.GetDB()
	target := &model.User{Username: "batch-endpoint-owner", Password: "x", Enable: true, IsSuperAdmin: true}
	if err := db.Create(target).Error; err != nil {
		t.Fatal(err)
	}
	svc := &service.AccountService{}
	first, err := svc.SaveAccountWithoutInbound(map[string]any{"email": "batch-endpoint-one", "enable": false}, env.admin.Id)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.SaveAccountWithoutInbound(map[string]any{"email": "batch-endpoint-two", "enable": false}, env.admin.Id)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"accountIds":[%d,%d],"ownerId":%d}`, first.Id, second.Id, target.Id)
	result := postOwnership(t, env.admin, body, "application/json")
	mustSucceed(t, result, "batch ownership endpoint")
	for _, email := range []string{"batch-endpoint-one", "batch-endpoint-two"} {
		a, err := svc.GetAccountByEmail(email)
		if err != nil || a == nil || a.OwnerAdminID != target.Id || !a.OwnerConfirmed {
			t.Fatalf("%s owner was not transferred: %+v %v", email, a, err)
		}
	}
}

func TestSuperAdminBatchOwnershipEndpointRejectsMixedSingleAndMultipleIDs(t *testing.T) {
	env := newBulkMembershipEnv(t)
	result := postOwnership(t, env.admin, `{"accountId":1,"accountIds":[2,3],"ownerId":1}`, "application/json")
	if result["success"] == true {
		t.Fatalf("ambiguous selection was accepted: %+v", result)
	}
}
