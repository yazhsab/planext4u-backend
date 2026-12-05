package adminshell

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

const SegmentedPushPath = "/admin/api/v1/support/broadcasts"
const BroadcastAudiencesPath = "/admin/api/v1/support/broadcast-audiences"
const segmentedPushPage = "/support/broadcasts"
const broadcastPageSize = 20

type broadcastAudience struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Revision           int64  `json:"revision"`
	MembershipRevision int64  `json:"membership_revision"`
}

type broadcastSummary struct {
	ID                 string    `json:"id"`
	AudienceID         string    `json:"audience_id"`
	AudienceRevision   int64     `json:"audience_revision"`
	MembershipRevision int64     `json:"membership_revision"`
	MemberCount        int       `json:"member_count"`
	DueAt              time.Time `json:"due_at"`
	ExpiresAt          time.Time `json:"expires_at"`
	CreatedAt          time.Time `json:"created_at"`
	Cancelled          bool      `json:"cancelled"`
	Subject            string    `json:"subject"`
	Body               string    `json:"body"`
	Targets            int64     `json:"targets"`
	Pending            int64     `json:"pending"`
	Accepted           int64     `json:"accepted"`
	Suppressed         int64     `json:"suppressed"`
	Failed             int64     `json:"failed"`
	Unknown            int64     `json:"unknown"`
	Stopped            int64     `json:"stopped"`
}

func (r *PostgresEmailDeliveryReview) SegmentedPushReady(ctx context.Context) error {
	var ready bool
	err := r.pool.QueryRow(ctx, `
        SELECT COALESCE(has_function_privilege(current_user,to_regprocedure('notification.admin_segmented_push(uuid,text,uuid,integer)'),'EXECUTE')
          AND has_function_privilege(current_user,to_regprocedure('notification.apply_segmented_push(uuid,text,text,uuid,uuid)'),'EXECUTE')
          AND NOT has_table_privilege(current_user,to_regclass('notification.segmented_push_targets'),'SELECT'),false)
    `).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("segmented push schema or grants are unavailable")
	}
	return nil
}

func (h *Handler) broadcastRead(audiences bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		session, capabilities, allowed := h.authorize(w, r, CapabilitySupportManage)
		if !allowed {
			return
		}
		principal := operationPrincipal(session.Principal, capabilities)
		if principal.Country != "IN" {
			writeProblem(w, r, http.StatusNotFound, "BROADCASTS_NOT_FOUND", "Broadcasts are unavailable in this country.")
			return
		}
		access, _ := policyAccess(r.Context())
		if access.Managed {
			principal.Roles = nil
		}
		before, ok := broadcastCursor(r.URL.RawQuery)
		if !ok {
			writeProblem(w, r, http.StatusUnprocessableEntity, "BROADCAST_CURSOR_INVALID", "Use a cursor from the broadcast workspace.")
			return
		}
		tx, err := h.emailDeliveries.begin(r.Context(), principal)
		if errors.Is(err, adminops.ErrForbidden) {
			writeProblem(w, r, http.StatusForbidden, "BROADCASTS_FORBIDDEN", "Communications access is required.")
			return
		}
		if err != nil {
			writeProblem(w, r, http.StatusServiceUnavailable, "BROADCASTS_UNAVAILABLE", "Try loading broadcasts again.")
			return
		}
		defer tx.Rollback(r.Context())
		if audiences {
			items := []broadcastAudience{}
			err = tx.QueryRow(r.Context(), `
                SELECT COALESCE(jsonb_agg(to_jsonb(p) ORDER BY p.id DESC),'[]'::jsonb) FROM (
                   SELECT id,name,revision,membership_revision FROM configuration.audience_groups
                   WHERE tenant_id=$1::uuid AND country='IN' AND enabled AND revision=computed_revision
                     AND membership_revision>0 AND last_error_code='' AND ($2::uuid IS NULL OR id<$2)
                   ORDER BY id DESC LIMIT $3
                ) p
            `, principal.TenantID, before, broadcastPageSize+1).Scan(&items)
			if err == nil {
				err = tx.Commit(r.Context())
			}
			if err == nil {
				writeBroadcastPage(w, items, func(value broadcastAudience) string { return value.ID })
				return
			}
		} else {
			items := []broadcastSummary{}
			err = tx.QueryRow(r.Context(), `
                SELECT COALESCE(jsonb_agg(to_jsonb(p) ORDER BY p.created_at DESC,p.id DESC),'[]'::jsonb)
                FROM notification.admin_segmented_push($1::text::uuid,'IN',$2::text::uuid,$3) p
            `, principal.TenantID, before, broadcastPageSize+1).Scan(&items)
			if err == nil {
				err = tx.Commit(r.Context())
			}
			if err == nil {
				writeBroadcastPage(w, items, func(value broadcastSummary) string { return value.ID })
				return
			}
		}
		writeProblem(w, r, http.StatusServiceUnavailable, "BROADCASTS_UNAVAILABLE", "Try loading broadcasts again.")
	}
}

func broadcastCursor(raw string) (*string, bool) {
	if raw == "" {
		return nil, true
	}
	if len(raw) > 64 {
		return nil, false
	}
	q, err := url.ParseQuery(raw)
	if err != nil || len(q) != 1 || len(q["before"]) != 1 {
		return nil, false
	}
	value := q.Get("before")
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil || id.String() != value {
		return nil, false
	}
	return &value, true
}

func writeBroadcastPage[T any](w http.ResponseWriter, items []T, id func(T) string) {
	var next string
	if len(items) > broadcastPageSize {
		items = items[:broadcastPageSize]
		next = id(items[broadcastPageSize-1])
	}
	writeJSON(w, http.StatusOK, struct {
		Items      []T    `json:"items"`
		NextBefore string `json:"next_before,omitempty"`
	}{items, next})
}
