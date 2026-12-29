package admin

import (
	"strings"
	"testing"
)

func TestAdminOperationIDHeaderAndAuditStages(t *testing.T) {
	logs := captureLogs(t)
	handler := New(Config{Password: testAdminPassword})
	response := directRequest(handler, "GET", "/admin/api/session", "", nil)
	operation := response.Header().Get("X-Admin-Operation-ID")
	if !strings.HasPrefix(operation, "adm-") || len(operation) < 8 {
		t.Fatalf("operation header = %q", operation)
	}
	text := logs.String()
	if !strings.Contains(text, `"operation_id":"`+operation+`"`) ||
		!strings.Contains(text, `"stage":"start"`) || !strings.Contains(text, `"stage":"finish"`) {
		t.Fatalf("audit stages missing operation %q: %s", operation, text)
	}
}
