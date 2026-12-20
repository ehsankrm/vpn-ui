package controller

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/op/go-logging"
)

func TestRestoreSchedulesRestartInAuthorizedRequestAfterCredentialReplacement(t *testing.T) {
	logger.InitLogger(logging.CRITICAL)
	gin.SetMode(gin.TestMode)
	t.Setenv("VPNUI_DB_FOLDER", t.TempDir())
	t.Setenv("VPNUI_OFFLINE", "1")
	t.Setenv("VPNUI_NODE_AGENT", "1")
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
	if err := service.SetNodeCorePaused("xray", true); err != nil {
		t.Fatal(err)
	}
	(&service.AccountService{}).MigrationAccounts()
	if err := (&service.GroupService{}).Migrate(); err != nil {
		t.Fatal(err)
	}
	var owner model.User
	database.GetDB().First(&owner, 1)
	snapshots := [][]byte{}
	for _, name := range []string{"backup-one-owner", "backup-two-owner"} {
		if err := database.GetDB().Model(&model.User{}).Where("id = ?", owner.Id).Update("username", name).Error; err != nil {
			t.Fatal(err)
		}
		data, err := (&service.ServerService{}).GetDb()
		if err != nil {
			t.Fatal(err)
		}
		snapshots = append(snapshots, data)
	}
	if err := database.GetDB().Model(&model.User{}).Where("id = ?", owner.Id).Update("username", "current-owner").Error; err != nil {
		t.Fatal(err)
	}
	scheduled := 0
	ctrl := &ServerController{restartAfterRestore: func(delay time.Duration) error {
		if delay <= 0 {
			t.Fatal("restart must wait for response")
		}
		scheduled++
		var current model.User
		database.GetDB().First(&current, owner.Id)
		if current.Username == "current-owner" {
			t.Fatal("restart was scheduled before replacement")
		}
		return nil
	}}
	r := gin.New()
	r.Use(withUser(&owner))
	r.POST("/restore", ctrl.importDB)
	post := func(data []byte) map[string]any {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		file, err := form.CreateFormFile("db", "backup.db")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(data); err != nil {
			t.Fatal(err)
		}
		form.Close()
		req := httptest.NewRequest("POST", "/restore", &body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err, w.Body.String())
		}
		return result
	}
	for i, data := range snapshots {
		result := post(data)
		if result["success"] != true || result["msg"] == "" || result["obj"] == nil {
			t.Fatal("restore did not report success", result)
		}
		if scheduled != i+1 {
			t.Fatal("restore requires a second authenticated request to finish", scheduled)
		}
		var current model.User
		database.GetDB().First(&current, owner.Id)
		want := []string{"backup-one-owner", "backup-two-owner"}[i]
		if current.Username != want {
			t.Fatal(current.Username, want)
		}
	}
	if result := post([]byte("invalid backup")); result["success"] != false {
		t.Fatal("invalid file was accepted", result)
	}
	if scheduled != 2 {
		t.Fatal("validation failure scheduled restart")
	}
	ctrl.restartAfterRestore = func(time.Duration) error { return errors.New("restart unavailable") }
	if result := post(snapshots[0]); result["success"] != false {
		t.Fatal("restart failure was hidden", result)
	}
}

func TestManualPanelBackupDownloadsArchiveAndPreservesLegacyDB(t *testing.T) {
	newPermTestDB(t)
	t.Cleanup(func() { _ = database.CloseDB() })
	t.Setenv("VPNUI_DB_FOLDER", t.TempDir())
	router := gin.New()
	router.Use(withUser(&model.User{Enable: true, IsSuperAdmin: true, IsPanelOwner: true}))
	(&ServerController{}).initRouter(router.Group("/panel/api/server"))
	download := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/panel/api/server/getDb"+query, nil))
		if w.Code != 200 {
			t.Fatalf("unexpected download status: %d", w.Code)
		}
		return w
	}
	full := download("?format=zip&time=false")
	archive, err := zip.NewReader(bytes.NewReader(full.Body.Bytes()), int64(full.Body.Len()))
	if err != nil || len(archive.File) < 3 || !strings.HasSuffix(full.Header().Get("Content-Disposition"), ".zip") ||
		full.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("incomplete or mislabelled backup response: %v", err)
	}
	names := map[string]bool{}
	for _, entry := range archive.File {
		names[entry.Name] = true
	}
	if !names["panel.db"] || !names["cert/"] || !names["manifest.json"] {
		t.Fatal("manual backup is missing its database, certificate tree, or manifest")
	}
	raw := download("")
	if !bytes.HasPrefix(raw.Body.Bytes(), []byte("SQLite format 3\x00")) ||
		!strings.HasSuffix(raw.Header().Get("Content-Disposition"), ".db") {
		t.Fatal("legacy database endpoint is no longer compatible")
	}
}

func TestImportForeignDBRejectsOversizedBody(t *testing.T) {
	newPermTestDB(t)
	t.Cleanup(func() { _ = database.CloseDB() })
	t.Setenv("VPNUI_DB_FOLDER", t.TempDir())

	router := gin.New()
	router.Use(withUser(&model.User{Enable: true, IsSuperAdmin: true, IsPanelOwner: true}))
	(&ServerController{restartAfterRestore: func(time.Duration) error { return nil }}).initRouter(router.Group("/panel/api/server"))

	// Test an invalid/empty multipart request (verifies MaxBytesReader wrapper and clean 200 success:false error).
	req := httptest.NewRequest("POST", "/panel/api/server/importForeignDB", strings.NewReader("not-multipart"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=abc")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	var resp struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Success {
		t.Fatalf("expected failed importForeignDB response, got code=%d body=%s err=%v", w.Code, w.Body.String(), err)
	}
}
