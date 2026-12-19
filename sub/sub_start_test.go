package sub

import (
	"net"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/op/go-logging"
)

func TestSubServerStartFailureCleansUpActivatedResources(t *testing.T) {
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	logger.InitLogger(logging.CRITICAL)
	if err := database.InitDB(filepath.Join(t.TempDir(), "sub-start-fail.db")); err != nil {
		t.Fatalf("init test db: %v", err)
	}
	t.Cleanup(func() {
		_ = database.CloseDB()
		logger.CloseLogger()
	})

	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	defer occupiedLn.Close()
	port := occupiedLn.Addr().(*net.TCPAddr).Port

	db := database.GetDB()
	for k, v := range map[string]string{
		"subEnable": "true",
		"subListen": "127.0.0.1",
		"subPort":   strconv.Itoa(port),
	} {
		if err := db.Save(&model.Setting{Key: k, Value: v}).Error; err != nil {
			t.Fatalf("save setting %s: %v", k, err)
		}
	}

	s := NewServer()
	if err := s.Start(); err == nil {
		_ = s.Stop()
		t.Fatal("expected sub.Server.Start() to fail when port is already bound")
	}

	if s.GetCtx().Err() == nil {
		t.Fatal("expected sub.Server context to be canceled by Start() cleanup")
	}
	if s.listener != nil || s.httpServer != nil {
		t.Fatalf("expected listener and httpServer to remain nil after failed listen, got listener=%v httpServer=%v", s.listener, s.httpServer)
	}
}
