package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"xpost/internal/telegram"
)

func TestSendDeployLogIncludesAdminProvidersURL(t *testing.T) {
	var sentChat, sentText string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			http.NotFound(w, r)
			return
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode sendMessage: %v", err)
			return
		}
		sentChat, _ = payload["chat_id"].(string)
		sentText, _ = payload["text"].(string)
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	defer api.Close()

	build := "deploy-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	sum := sha256.Sum256([]byte(build))
	marker := filepath.Join(os.TempDir(), "xpost-deploy-"+hex.EncodeToString(sum[:8])+".sent")
	_ = os.Remove(marker)
	t.Cleanup(func() { _ = os.Remove(marker) })

	tg := telegram.New(telegram.Config{
		Token: "deploy-test-token", PublicBase: "https://xpost.test",
		APIBase: api.URL, Client: api.Client(),
	}, nil)
	s := &server{cfg: Config{
		Build:         build,
		PublicBase:    "https://xpost.test/",
		DeployLogChat: "12345",
		DeployNotes:   "测试更新说明",
		// AdminPassword intentionally empty: the URL must still be present and
		// the message notes that the admin surface answers 404 until configured.
	}}
	s.sendDeployLog(tg)

	if sentChat != "12345" {
		t.Fatalf("deploy log chat = %q, want 12345", sentChat)
	}
	for _, want := range []string{
		"地址：https://xpost.test/",
		"AI Provider 管理页：https://xpost.test/admin/providers",
		"（未配置管理员环境变量时返回 404）",
		"build：" + build,
		"本次更新：\n测试更新说明",
	} {
		if !strings.Contains(sentText, want) {
			t.Fatalf("deploy log missing %q:\n%s", want, sentText)
		}
	}
	if got := s.getDeployStatus(); got != "sent" {
		t.Fatalf("deploy status = %q, want sent", got)
	}
}
