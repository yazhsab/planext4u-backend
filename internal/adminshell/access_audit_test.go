package adminshell

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/audit"
)

type failingAccessAudit struct{ t *testing.T }

func (f failingAccessAudit) Record(ctx context.Context, _ audit.Principal, _ audit.RecordRequest) (audit.Entry, error) {
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > accessAuditTimeout || ctx.Err() != nil {
		f.t.Fatal("denial recording must have a fresh bounded context")
	}
	return audit.Entry{}, errors.New("internal audit database detail")
}

func TestAccessAuditUnavailableStillDeniesWithSanitizedCorrelatedLog(t *testing.T) {
	var logs bytes.Buffer
	h := Handler{clock: time.Now, logger: slog.New(slog.NewJSONHandler(&logs, nil)), accessAudit: failingAccessAudit{t}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := httptest.NewRequest(http.MethodPut, "/admin/api/v1/cms/pages/secret-path/draft?token=secret-query", nil).WithContext(ctx)
	r.Pattern = "PUT /admin/api/v1/cms/pages/{page_id}/draft"
	r.Header.Set("X-Correlation-ID", "secret-header")
	h.bindAccessAudit(r, Principal{TenantID: uuid.NewString(), SubjectID: uuid.NewString(), SelectedCountry: "IN"})
	w := httptest.NewRecorder()
	writeProblem(w, r, http.StatusForbidden, "ADMIN_PERMISSION_FORBIDDEN", "Access denied.")
	id := w.Header().Get("X-Correlation-ID")
	if w.Code != http.StatusForbidden || uuid.Validate(id) != nil || !strings.Contains(w.Body.String(), id) || !strings.Contains(logs.String(), id) {
		t.Fatal("audit outage changed the authorization decision or lost correlation")
	}
	for _, value := range []string{"secret-path", "secret-query", "secret-header", "internal audit database detail"} {
		if strings.Contains(logs.String(), value) || strings.Contains(w.Body.String(), value) {
			t.Fatalf("denial exposed %q", value)
		}
	}
}
