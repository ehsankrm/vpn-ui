package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
)

func TestTelegramBackupReportHostnameAppearsOnce(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "tgbot_backup_report.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	if err := locale.InitLocalizer(os.DirFS(".."), &SettingService{}); err != nil {
		t.Fatalf("InitLocalizer: %v", err)
	}

	const wantHost = "edge-nl-unique-01.example"
	if err := database.GetDB().Create(&model.Setting{Key: "serverName", Value: wantHost}).Error; err != nil {
		t.Fatalf("save serverName: %v", err)
	}

	tg := &Tgbot{}
	msgs := tg.telegramBackupReport(time.Now())
	if len(msgs) == 0 {
		t.Fatalf("expected non-empty backup report")
	}
	header := strings.SplitN(msgs[0], "\n", 3)
	_ = header
	if got := strings.Count(msgs[0], wantHost); got != 1 {
		t.Fatalf("expected hostname %q to appear exactly once in backup report header, got %d in:\n%s", wantHost, got, msgs[0])
	}
}
